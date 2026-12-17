export function el(doc, tag, options = {}, children = []) {
  const node = doc.createElement(tag);
  if (options.class) {
    node.className = options.class;
  }
  if (options.text !== undefined && options.text !== null) {
    node.textContent = String(options.text);
  }
  if (options.attrs) {
    for (const [key, value] of Object.entries(options.attrs)) {
      if (value === undefined || value === null || value === false) {
        continue;
      }
      node.setAttribute(key, String(value));
    }
  }
  if (options.props) {
    for (const [key, value] of Object.entries(options.props)) {
      if (value === undefined) {
        continue;
      }
      node[key] = value;
    }
  }
  if (options.on) {
    for (const [eventName, handler] of Object.entries(options.on)) {
      if (typeof handler === "function") {
        node.addEventListener(eventName, handler);
      }
    }
  }
  appendChildren(doc, node, children);
  return node;
}

export function appendChildren(doc, parent, children) {
  const list = Array.isArray(children) ? children : [children];
  for (const child of list) {
    if (child === undefined || child === null || child === false) {
      continue;
    }
    if (Array.isArray(child)) {
      appendChildren(doc, parent, child);
    } else if (typeof child === "string" || typeof child === "number") {
      parent.appendChild(doc.createTextNode(String(child)));
    } else {
      parent.appendChild(child);
    }
  }
  return parent;
}

export function replaceChildren(doc, parent, children = []) {
  if (typeof parent.replaceChildren === "function") {
    parent.replaceChildren();
  } else {
    while (parent.firstChild) {
      parent.removeChild(parent.firstChild);
    }
  }
  appendChildren(doc, parent, children);
  return parent;
}

const ICONS = {
  inbox: [
    ["path", { d: "M4 6.5A2.5 2.5 0 0 1 6.5 4h11A2.5 2.5 0 0 1 20 6.5v8a2.5 2.5 0 0 1-2.5 2.5H10l-4.5 3v-3.2A2.5 2.5 0 0 1 4 14.3V6.5Z" }],
    ["path", { d: "M8 8.8h8M8 12h5.5" }],
  ],
  runs: [
    ["rect", { x: "4", y: "4", width: "6", height: "6", rx: "1.5" }],
    ["rect", { x: "14", y: "4", width: "6", height: "6", rx: "1.5" }],
    ["rect", { x: "4", y: "14", width: "6", height: "6", rx: "1.5" }],
    ["rect", { x: "14", y: "14", width: "6", height: "6", rx: "1.5" }],
  ],
  dots: [
    ["circle", { cx: "5", cy: "12", r: "1.4", fill: "currentColor", stroke: "none" }],
    ["circle", { cx: "12", cy: "12", r: "1.4", fill: "currentColor", stroke: "none" }],
    ["circle", { cx: "19", cy: "12", r: "1.4", fill: "currentColor", stroke: "none" }],
  ],
  search: [
    ["circle", { cx: "11", cy: "11", r: "6.5" }],
    ["path", { d: "m16 16 4 4" }],
  ],
  sidebar: [
    ["rect", { x: "3.5", y: "4.5", width: "17", height: "15", rx: "2.5" }],
    ["path", { d: "M9 4.5v15" }],
  ],
  refresh: [
    ["path", { d: "M20 11a8 8 0 0 0-14.2-4.3L4 8.5" }],
    ["path", { d: "M4 4.5v4h4" }],
    ["path", { d: "M4 13a8 8 0 0 0 14.2 4.3L20 15.5" }],
    ["path", { d: "M20 19.5v-4h-4" }],
  ],
  close: [
    ["path", { d: "m6 6 12 12" }],
    ["path", { d: "m18 6-12 12" }],
  ],
  back: [["path", { d: "m14.5 5-7 7 7 7" }]],
  chevron: [["path", { d: "m9 5 7 7-7 7" }]],
  "arrow-up": [
    ["path", { d: "M12 19V5" }],
    ["path", { d: "m6 11 6-6 6 6" }],
  ],
  "arrow-down": [
    ["path", { d: "M12 5v14" }],
    ["path", { d: "m6 13 6 6 6-6" }],
  ],
  steer: [
    ["path", { d: "M6 18c0-6.2 3.2-9.4 9.4-9.4H19" }],
    ["path", { d: "m15.5 5 3.5 3.6-3.5 3.6" }],
  ],
  stop: [["rect", { x: "6", y: "6", width: "12", height: "12", rx: "2.6", fill: "currentColor", stroke: "none" }]],
  shield: [
    ["path", { d: "M12 3.5 19 6v5.2c0 4.3-2.8 7.5-7 9.3-4.2-1.8-7-5-7-9.3V6l7-2.5Z" }],
    ["path", { d: "m9 12 2 2 4-4" }],
  ],
  spark: [
    ["path", { d: "m12 3.5 1.9 5.6L19.5 11l-5.6 1.9L12 18.5l-1.9-5.6L4.5 11l5.6-1.9L12 3.5Z" }],
    ["path", { d: "M19 17v3M17.5 18.5h3" }],
  ],
  branch: [
    ["circle", { cx: "6", cy: "5", r: "1.6" }],
    ["circle", { cx: "6", cy: "19", r: "1.6" }],
    ["circle", { cx: "18", cy: "7", r: "1.6" }],
    ["path", { d: "M6 6.6v10.8M18 8.6c0 4.4-4.2 4.8-8.2 5.4" }],
  ],
  folder: [
    [
      "path",
      {
        d: "M3.8 7.2A2.2 2.2 0 0 1 6 5h3.3c.6 0 1.2.25 1.65.7l1.05 1.05c.3.3.72.47 1.15.47H18a2.2 2.2 0 0 1 2.2 2.2v6.38A2.2 2.2 0 0 1 18 17.8H6a2.2 2.2 0 0 1-2.2-2.2V7.2Z",
      },
    ],
  ],
  "chevron-down": [["path", { d: "m6 9 6 6 6-6" }]],
};

export function svgIcon(doc, name, options = {}) {
  const namespace = "http://www.w3.org/2000/svg";
  const create = (tag) =>
    typeof doc.createElementNS === "function" ? doc.createElementNS(namespace, tag) : doc.createElement(tag);
  const svg = create("svg");
  const size = Number.isFinite(Number(options.size)) && Number(options.size) > 0 ? Number(options.size) : 20;
  svg.setAttribute("viewBox", "0 0 24 24");
  svg.setAttribute("width", String(size));
  svg.setAttribute("height", String(size));
  svg.setAttribute("fill", "none");
  svg.setAttribute("stroke", "currentColor");
  svg.setAttribute("stroke-width", "1.8");
  svg.setAttribute("stroke-linecap", "round");
  svg.setAttribute("stroke-linejoin", "round");
  svg.setAttribute("aria-hidden", "true");
  svg.setAttribute("focusable", "false");
  if (options.class) {
    svg.setAttribute("class", String(options.class));
  }
  const shapes = ICONS[name] || ICONS.dots;
  for (const [tag, attrs] of shapes) {
    const child = create(tag);
    for (const [key, value] of Object.entries(attrs)) {
      child.setAttribute(key, String(value));
    }
    svg.appendChild(child);
  }
  return svg;
}

export function isSafeHttpUrl(value) {
  const raw = String(value || "").trim();
  if (!raw) {
    return "";
  }
  try {
    const parsed = new URL(raw);
    if (parsed.protocol === "http:" || parsed.protocol === "https:") {
      return parsed.href;
    }
  } catch {
    return "";
  }
  return "";
}

function resolveNavigator(doc) {
  try {
    if (doc && doc.defaultView && doc.defaultView.navigator) {
      return doc.defaultView.navigator;
    }
  } catch {
    // 忽略受限 WebView 的 defaultView 访问异常。
  }
  try {
    if (typeof globalThis !== "undefined" && globalThis.navigator) {
      return globalThis.navigator;
    }
  } catch {
    // 无 navigator 时回退 DOM 复制。
  }
  return null;
}

export async function copyTextFallback(doc, text) {
  const value = String(text ?? "");
  const nav = resolveNavigator(doc);
  if (nav && nav.clipboard && typeof nav.clipboard.writeText === "function") {
    try {
      await nav.clipboard.writeText(value);
      return true;
    } catch {
      // 非安全上下文或权限拒绝时走 textarea + execCommand 降级。
    }
  }
  if (!doc || typeof doc.createElement !== "function") {
    return false;
  }
  const area = doc.createElement("textarea");
  area.value = value;
  if (typeof area.setAttribute === "function") {
    area.setAttribute("readonly", "");
    area.setAttribute("aria-hidden", "true");
  }
  try {
    if (area.style) {
      area.style.position = "fixed";
      area.style.top = "-9999px";
      area.style.left = "-9999px";
      area.style.opacity = "0";
    }
  } catch {
    // 忽略样式设置异常，复制仍可继续尝试。
  }
  const host = doc.body || doc.documentElement || null;
  if (host && typeof host.appendChild === "function") {
    host.appendChild(area);
  }
  try {
    if (typeof area.focus === "function") {
      area.focus();
    }
    if (typeof area.select === "function") {
      area.select();
    }
    if (typeof area.setSelectionRange === "function") {
      area.setSelectionRange(0, value.length);
    }
    if (typeof doc.execCommand !== "function") {
      return false;
    }
    return Boolean(doc.execCommand("copy"));
  } catch {
    return false;
  } finally {
    if (area.parentNode && typeof area.parentNode.removeChild === "function") {
      area.parentNode.removeChild(area);
    } else if (typeof area.remove === "function") {
      area.remove();
    }
  }
}

const USER_TEXT_WRAPPER_TAGS = [
  "ADDITIONAL_METADATA",
  "USER_SETTINGS_CHANGE",
  "CONTEXT_SUMMARY",
  "SYSTEM_MESSAGE",
];

function trimUserTextBlankLines(text) {
  const lines = String(text || "")
    .replace(/\r\n?/g, "\n")
    .split("\n");
  while (lines.length > 0 && lines[0].trim() === "") {
    lines.shift();
  }
  while (lines.length > 0 && lines[lines.length - 1].trim() === "") {
    lines.pop();
  }
  return lines.join("\n").trim();
}

function uploadedImageCount(text) {
  const match = String(text || "").match(
    /The user has uploaded\s+(\d+)\s+image(?:\(s\)|s)?/i,
  );
  if (!match) {
    return 0;
  }
  const count = Number.parseInt(match[1], 10);
  return Number.isFinite(count) && count > 0 ? count : 0;
}

function asciiUpper(text) {
  return String(text || "").replace(/[a-z]/g, (char) => char.toUpperCase());
}

function findClosingUserMarkupTag(upper, closeToken, fromIndex) {
  let search = fromIndex;
  while (search < upper.length) {
    const close = upper.indexOf(closeToken, search);
    if (close === -1) {
      return null;
    }
    const afterName = close + closeToken.length;
    const boundary = upper.charAt(afterName);
    if (boundary && boundary !== ">" && !/\s/.test(boundary)) {
      search = close + 1;
      continue;
    }
    const closeEnd = upper.indexOf(">", afterName);
    if (closeEnd === -1) {
      return null;
    }
    if (upper.slice(afterName, closeEnd).trim() !== "") {
      search = close + 1;
      continue;
    }
    return { start: close, end: closeEnd };
  }
  return null;
}

function stripUserTextWrapperTag(raw, tag) {
  const upper = asciiUpper(raw);
  const openToken = `<${tag}`;
  const closeToken = `</${tag}`;
  const parts = [];
  let cursor = 0;
  while (cursor < raw.length) {
    const open = upper.indexOf(openToken, cursor);
    if (open === -1) {
      parts.push(raw.slice(cursor));
      break;
    }
    const afterName = open + openToken.length;
    const boundary = upper.charAt(afterName);
    if (!boundary || (boundary !== ">" && !/\s/.test(boundary))) {
      parts.push(raw.slice(cursor, open + 1));
      cursor = open + 1;
      continue;
    }
    const openEnd = boundary === ">" ? afterName : upper.indexOf(">", afterName);
    if (openEnd === -1) {
      parts.push(raw.slice(cursor));
      break;
    }
    const closing = findClosingUserMarkupTag(upper, closeToken, openEnd + 1);
    if (!closing) {
      parts.push(raw.slice(cursor));
      break;
    }
    parts.push(raw.slice(cursor, open));
    parts.push("\n");
    cursor = closing.end + 1;
  }
  return parts.join("");
}

export function cleanUserMessageText(text) {
  const raw = String(text ?? "").replace(/\r\n?/g, "\n");
  const upper = asciiUpper(raw);
  const openToken = "<USER_REQUEST";
  const closeToken = "</USER_REQUEST";
  const bodies = [];
  let matchedRequest = false;
  let cursor = 0;
  while (cursor < raw.length) {
    const open = upper.indexOf(openToken, cursor);
    if (open === -1) {
      break;
    }
    const afterName = open + openToken.length;
    const boundary = upper.charAt(afterName);
    if (!boundary || (boundary !== ">" && !/\s/.test(boundary))) {
      cursor = open + 1;
      continue;
    }
    const openEnd = boundary === ">" ? afterName : upper.indexOf(">", afterName);
    if (openEnd === -1) {
      break;
    }
    const closing = findClosingUserMarkupTag(upper, closeToken, openEnd + 1);
    if (!closing) {
      break;
    }
    matchedRequest = true;
    const body = trimUserTextBlankLines(raw.slice(openEnd + 1, closing.start));
    if (body) {
      bodies.push(body);
    }
    cursor = closing.end + 1;
  }
  const images = uploadedImageCount(raw);
  if (matchedRequest) {
    let body = bodies.join("\n\n");
    if (!body) {
      return images > 0 ? `[已发送 ${images} 张图片]` : "";
    }
    if (raw.includes("[WeClaw/飞书]") && !body.includes("[WeClaw/飞书]")) {
      body = `[WeClaw/飞书] ${body}`;
    }
    if (images > 0) {
      body = `${body.replace(/\s+$/, "")}\n\n[附 ${images} 张图片]`;
    }
    return trimUserTextBlankLines(body);
  }
  let stripped = raw;
  for (const tag of USER_TEXT_WRAPPER_TAGS) {
    stripped = stripUserTextWrapperTag(stripped, tag);
  }
  return trimUserTextBlankLines(stripped);
}

function isInlineWordChar(char) {
  return Boolean(char) && /[\p{L}\p{N}]/u.test(char);
}

function parseMarkdownTableRow(line) {
  let text = String(line || "").trim();
  if (text.startsWith("|")) {
    text = text.slice(1);
  }
  if (text.endsWith("|") && !text.endsWith("\\|")) {
    text = text.slice(0, -1);
  }
  const cells = [];
  let current = "";
  for (let index = 0; index < text.length; index += 1) {
    const char = text[index];
    if (char === "\\" && text[index + 1] === "|") {
      current += "|";
      index += 1;
      continue;
    }
    if (char === "|") {
      cells.push(current.trim());
      current = "";
      continue;
    }
    current += char;
  }
  cells.push(current.trim());
  return cells;
}

function isMarkdownTableDivider(line) {
  if (!String(line || "").includes("|")) {
    return false;
  }
  const cells = parseMarkdownTableRow(line);
  return cells.length > 0 && cells.every((cell) => /^:?-{3,}:?$/.test(cell));
}

function parseMarkdownTableAlignments(line) {
  return parseMarkdownTableRow(line).map((cell) => {
    const value = String(cell || "").trim();
    const left = value.startsWith(":");
    const right = value.endsWith(":");
    if (left && right) {
      return "md-align-center";
    }
    if (right) {
      return "md-align-right";
    }
    if (left) {
      return "md-align-left";
    }
    return "md-align-left";
  });
}

function isMarkdownTableStart(lines, index) {
  if (index + 1 >= lines.length || !String(lines[index] || "").includes("|")) {
    return false;
  }
  if (!isMarkdownTableDivider(lines[index + 1])) {
    return false;
  }
  const headers = parseMarkdownTableRow(lines[index]);
  const dividers = parseMarkdownTableRow(lines[index + 1]);
  return headers.length > 0 && headers.length === dividers.length;
}

function isMarkdownHorizontalRule(line) {
  return /^\s{0,3}(?:(?:\*\s*){3,}|(?:-\s*){3,}|(?:_\s*){3,})$/.test(
    String(line || ""),
  );
}

function appendInline(doc, parent, text, { allowLinks = true } = {}) {
  const source = String(text || "");
  let index = 0;
  let buffer = "";
  const flush = () => {
    if (buffer) {
      parent.appendChild(doc.createTextNode(buffer));
      buffer = "";
    }
  };
  while (index < source.length) {
    const char = source[index];
    if (char === "`") {
      const close = source.indexOf("`", index + 1);
      if (close !== -1) {
        flush();
        const code = source.slice(index + 1, close);
        parent.appendChild(el(doc, "code", { class: "inline-code", text: code }));
        index = close + 1;
        continue;
      }
    }
    if (char === "*" && source[index + 1] === "*") {
      const close = source.indexOf("**", index + 2);
      if (close !== -1) {
        flush();
        const strong = el(doc, "strong");
        appendInline(doc, strong, source.slice(index + 2, close), { allowLinks });
        parent.appendChild(strong);
        index = close + 2;
        continue;
      }
    }
    if (char === "_" && source[index + 1] !== "_") {
      const left = index > 0 ? source[index - 1] : "";
      if (!isInlineWordChar(left)) {
        let close = source.indexOf("_", index + 1);
        while (close !== -1 && isInlineWordChar(source[close + 1] || "")) {
          close = source.indexOf("_", close + 1);
        }
        if (close !== -1 && close > index + 1) {
          flush();
          const emphasis = el(doc, "em");
          appendInline(doc, emphasis, source.slice(index + 1, close), { allowLinks });
          parent.appendChild(emphasis);
          index = close + 1;
          continue;
        }
      }
    }
    if (char === "*" && source[index + 1] !== "*") {
      const close = source.indexOf("*", index + 1);
      if (close !== -1 && close > index + 1) {
        flush();
        const emphasis = el(doc, "em");
        appendInline(doc, emphasis, source.slice(index + 1, close), { allowLinks });
        parent.appendChild(emphasis);
        index = close + 1;
        continue;
      }
    }
    if (allowLinks && char === "[") {
      const labelEnd = source.indexOf("](", index + 1);
      if (labelEnd !== -1) {
        const urlEnd = source.indexOf(")", labelEnd + 2);
        if (urlEnd !== -1) {
          const label = source.slice(index + 1, labelEnd);
          const rawUrl = source.slice(labelEnd + 2, urlEnd);
          const safeUrl = isSafeHttpUrl(rawUrl);
          flush();
          if (safeUrl) {
            const link = el(doc, "a", {
              attrs: { href: safeUrl, target: "_blank", rel: "noopener noreferrer" },
            });
            appendInline(doc, link, label, { allowLinks: false });
            parent.appendChild(link);
          } else {
            appendInline(doc, parent, label, { allowLinks: false });
          }
          index = urlEnd + 1;
          continue;
        }
      }
    }
    buffer += char;
    index += 1;
  }
  flush();
}

function appendCodeBlock(doc, container, language, codeText, options) {
  const wrapper = el(doc, "div", { class: "code-block" });
  const header = el(doc, "div", { class: "code-header" });
  header.appendChild(el(doc, "span", { class: "code-lang", text: language || "code" }));
  const actions = el(doc, "span", { class: "code-actions" });
  const wrapButton = el(doc, "button", {
    class: "code-wrap-toggle",
    text: "换行",
    attrs: {
      type: "button",
      "data-action": "toggle-code-wrap",
      "aria-label": "切换代码块换行",
      "aria-pressed": "false",
    },
  });
  wrapButton.addEventListener("click", () => {
    const wrapped = wrapper.className.split(/\s+/).includes("wrapped");
    wrapper.className = wrapped ? "code-block" : "code-block wrapped";
    wrapButton.textContent = wrapped ? "换行" : "横滑";
    wrapButton.setAttribute("aria-pressed", wrapped ? "false" : "true");
  });
  const copyButton = el(doc, "button", {
    class: "code-copy",
    text: "复制",
    attrs: { type: "button", "aria-label": "复制代码" },
  });
  copyButton.addEventListener("click", async () => {
    try {
      const copied =
        typeof options.copyText === "function"
          ? await options.copyText(codeText)
          : await copyTextFallback(doc, codeText);
      copyButton.textContent = copied === false ? "复制失败" : "已复制";
    } catch {
      copyButton.textContent = "复制失败";
    }
  });
  actions.appendChild(wrapButton);
  actions.appendChild(copyButton);
  header.appendChild(actions);
  wrapper.appendChild(header);
  const scroller = el(doc, "pre", { class: "code-scroll" });
  scroller.appendChild(el(doc, "code", { text: codeText }));
  wrapper.appendChild(scroller);
  container.appendChild(wrapper);
}

export function renderMarkdown(doc, markdown, options = {}) {
  const container = el(doc, "div", { class: "markdown" });
  const lines = String(markdown || "").replace(/\r\n?/g, "\n").split("\n");
  let index = 0;
  while (index < lines.length) {
    const line = lines[index];
    if (line.trim() === "") {
      index += 1;
      continue;
    }
    const fence = line.match(/^\s*```(.*)$/);
    if (fence) {
      const language = fence[1].trim().split(/\s+/)[0] || "";
      const codeLines = [];
      index += 1;
      while (index < lines.length && !/^\s*```\s*$/.test(lines[index])) {
        codeLines.push(lines[index]);
        index += 1;
      }
      if (index < lines.length) {
        index += 1;
      }
      appendCodeBlock(doc, container, language, codeLines.join("\n"), options);
      continue;
    }
    const heading = line.match(/^\s{0,3}(#{1,6})\s+(.+?)\s*#*\s*$/);
    if (heading) {
      const level = Math.min(6, heading[1].length);
      const node = el(doc, `h${level}`);
      appendInline(doc, node, heading[2]);
      container.appendChild(node);
      index += 1;
      continue;
    }
    if (isMarkdownTableStart(lines, index)) {
      const headers = parseMarkdownTableRow(line);
      const alignments = parseMarkdownTableAlignments(lines[index + 1]);
      const wrapper = el(doc, "div", { class: "md-table-wrap" });
      const table = el(doc, "table");
      const thead = el(doc, "thead");
      const headRow = el(doc, "tr");
      headers.forEach((cell, column) => {
        const th = el(doc, "th", { class: alignments[column] || "" });
        appendInline(doc, th, cell);
        headRow.appendChild(th);
      });
      thead.appendChild(headRow);
      table.appendChild(thead);
      index += 2;
      const tbody = el(doc, "tbody");
      while (index < lines.length) {
        const rowLine = lines[index];
        if (rowLine.trim() === "" || !rowLine.includes("|")) {
          break;
        }
        const cells = parseMarkdownTableRow(rowLine);
        const row = el(doc, "tr");
        for (let column = 0; column < headers.length; column += 1) {
          const td = el(doc, "td", { class: alignments[column] || "" });
          appendInline(doc, td, cells[column] || "");
          row.appendChild(td);
        }
        tbody.appendChild(row);
        index += 1;
      }
      table.appendChild(tbody);
      wrapper.appendChild(table);
      container.appendChild(wrapper);
      continue;
    }
    if (isMarkdownHorizontalRule(line)) {
      container.appendChild(el(doc, "hr", { class: "md-hr" }));
      index += 1;
      continue;
    }
    if (/^\s{0,3}>\s?/.test(line)) {
      const quoteLines = [];
      while (index < lines.length && /^\s{0,3}>\s?/.test(lines[index])) {
        quoteLines.push(lines[index].replace(/^\s{0,3}>\s?/, ""));
        index += 1;
      }
      const quote = el(doc, "blockquote");
      const paragraph = el(doc, "p");
      quoteLines.forEach((quoteLine, lineIndex) => {
        if (lineIndex > 0) {
          paragraph.appendChild(el(doc, "br"));
        }
        appendInline(doc, paragraph, quoteLine);
      });
      quote.appendChild(paragraph);
      container.appendChild(quote);
      continue;
    }
    const listItem = line.match(/^\s*([-*+]|\d+\.)\s+(.+)$/);
    if (listItem) {
      const ordered = /\d+\./.test(listItem[1]);
      const list = el(doc, ordered ? "ol" : "ul");
      while (index < lines.length) {
        const match = lines[index].match(/^\s*([-*+]|\d+\.)\s+(.+)$/);
        if (!match || /\d+\./.test(match[1]) !== ordered) {
          break;
        }
        const item = el(doc, "li");
        appendInline(doc, item, match[2]);
        list.appendChild(item);
        index += 1;
      }
      container.appendChild(list);
      continue;
    }
    const paragraph = el(doc, "p");
    let firstLine = true;
    while (index < lines.length) {
      const current = lines[index];
      if (
        current.trim() === "" ||
        /^\s*```/.test(current) ||
        /^\s{0,3}(#{1,6})\s+/.test(current) ||
        /^\s{0,3}>\s?/.test(current) ||
        /^\s*([-*+]|\d+\.)\s+/.test(current) ||
        isMarkdownHorizontalRule(current) ||
        isMarkdownTableStart(lines, index)
      ) {
        break;
      }
      if (!firstLine) {
        paragraph.appendChild(el(doc, "br"));
      }
      appendInline(doc, paragraph, current);
      firstLine = false;
      index += 1;
    }
    container.appendChild(paragraph);
  }
  return container;
}

function diffModeLabel(mode) {
  const normalized = String(mode || "").trim();
  if (normalized === "working-tree") {
    return "当前工作树变更";
  }
  if (normalized === "committed") {
    return "提交区间变更";
  }
  return normalized || "变更";
}

function isUntrackedFile(file) {
  if (!file || typeof file !== "object") {
    return false;
  }
  if (file.untracked === true || file.isUntracked === true || file.is_untracked === true) {
    return true;
  }
  if (file.tracked === false) {
    return true;
  }
  const status = String(file.status || file.state || file.changeType || "").trim().toLowerCase();
  return ["??", "?", "untracked", "untracked file", "untracked_file"].includes(status);
}

function extractPatch(file) {
  if (!file || typeof file !== "object") {
    return "";
  }
  for (const key of ["patch", "diff", "content"]) {
    if (typeof file[key] === "string") {
      return file[key];
    }
  }
  if (Array.isArray(file.hunks)) {
    return file.hunks
      .map((hunk) => {
        if (typeof hunk === "string") {
          return hunk;
        }
        if (hunk && typeof hunk === "object") {
          return String(hunk.text ?? hunk.patch ?? hunk.diff ?? hunk.content ?? "");
        }
        return "";
      })
      .filter(Boolean)
      .join("\n");
  }
  return "";
}

function countPatchLines(patch) {
  let additions = 0;
  let deletions = 0;
  for (const line of String(patch || "").split("\n")) {
    if (line.startsWith("+++") || line.startsWith("---")) {
      continue;
    }
    if (line.startsWith("+")) {
      additions += 1;
    } else if (line.startsWith("-")) {
      deletions += 1;
    }
  }
  return { additions, deletions };
}

function renderPatchLines(doc, patch) {
  const container = el(doc, "div", { class: "diff-patch" });
  const lines = String(patch || "").split("\n");
  let rendered = 0;
  let charCount = 0;
  let truncated = false;
  for (const line of lines) {
    const nextChars = charCount + line.length + 1;
    if (rendered >= MAX_DIFF_RENDER_LINES || nextChars > MAX_DIFF_RENDER_CHARS) {
      truncated = true;
      break;
    }
    let lineClass = "diff-line diff-line-context";
    if (line.startsWith("+++") || line.startsWith("---") || line.startsWith("@@")) {
      lineClass = "diff-line diff-line-meta";
    } else if (line.startsWith("+")) {
      lineClass = "diff-line diff-line-add";
    } else if (line.startsWith("-")) {
      lineClass = "diff-line diff-line-del";
    }
    container.appendChild(el(doc, "div", { class: lineClass, text: line }));
    rendered += 1;
    charCount = nextChars;
  }
  if (truncated) {
    container.appendChild(
      el(doc, "div", {
        class: "diff-render-hint",
        text: "内容较长，仅展示前段差异",
      }),
    );
  }
  return container;
}

export const MAX_DIFF_RENDER_LINES = 1500;
export const MAX_DIFF_RENDER_CHARS = 200000;

export function renderDiff(doc, diff) {
  const payload = diff && typeof diff === "object" ? diff : {};
  const container = el(doc, "div", { class: "diff-view" });
  const files = Array.isArray(payload.files) ? payload.files : [];
  const entries = files.map((file) => {
    const untracked = isUntrackedFile(file);
    const pathValue = String(
      file.path ?? file.file ?? file.filename ?? file.name ?? file.newPath ?? file.new_path ?? file.oldPath ?? "未知文件",
    );
    const status = String(file.status ?? file.state ?? file.changeType ?? "");
    const oldPath = String(file.oldPath ?? file.old_path ?? "");
    const patch = untracked ? "" : extractPatch(file);
    const computed = countPatchLines(patch);
    const additions = Number.isFinite(Number(file.additions)) ? Number(file.additions) : computed.additions;
    const deletions = Number.isFinite(Number(file.deletions)) ? Number(file.deletions) : computed.deletions;
    return { untracked, pathValue, status, oldPath, patch, additions, deletions };
  });
  const totalAdditions = entries.reduce((sum, entry) => sum + entry.additions, 0);
  const totalDeletions = entries.reduce((sum, entry) => sum + entry.deletions, 0);
  const header = el(doc, "div", { class: "diff-header" });
  header.appendChild(el(doc, "span", { class: "badge diff-mode-badge", text: diffModeLabel(payload.diffMode) }));
  if (payload.truncated) {
    header.appendChild(el(doc, "span", { class: "diff-truncated", text: "Diff 已截断，仅展示部分内容" }));
  }
  if (entries.length > 0) {
    header.appendChild(el(doc, "span", { class: "diff-summary", text: `${entries.length} 个文件` }));
    header.appendChild(el(doc, "span", { class: "diff-additions", text: `+${totalAdditions}` }));
    header.appendChild(el(doc, "span", { class: "diff-deletions", text: `-${totalDeletions}` }));
    const wrapToggle = el(doc, "button", {
      class: "diff-wrap-toggle",
      text: "换行",
      attrs: {
        type: "button",
        "data-action": "toggle-diff-wrap",
        "aria-label": "切换 Diff 换行",
        "aria-pressed": "false",
      },
    });
    wrapToggle.addEventListener("click", () => {
      const wrapped = container.className.split(/\s+/).includes("wrapped");
      container.className = wrapped ? "diff-view" : "diff-view wrapped";
      wrapToggle.textContent = wrapped ? "换行" : "横滑";
      wrapToggle.setAttribute("aria-pressed", wrapped ? "false" : "true");
    });
    header.appendChild(wrapToggle);
  }
  container.appendChild(header);
  if (entries.length === 0) {
    container.appendChild(el(doc, "p", { class: "empty-hint", text: "没有可展示的改动" }));
    return container;
  }
  entries.forEach((entry, index) => {
    const { untracked, pathValue, status, oldPath, patch, additions, deletions } = entry;
    const details = el(doc, "details", {
      class: "diff-file",
      props: { open: index === 0 },
    });
    const summary = el(doc, "summary", { class: "diff-file-summary" });
    const pathGroup = el(doc, "span", { class: "diff-file-path" });
    pathGroup.appendChild(el(doc, "span", { class: "diff-path", text: pathValue }));
    if (oldPath && oldPath !== pathValue) {
      pathGroup.appendChild(el(doc, "span", { class: "diff-old-path", text: `← ${oldPath}` }));
    }
    const statsGroup = el(doc, "span", { class: "diff-file-stats" });
    if (status) {
      statsGroup.appendChild(el(doc, "span", { class: "badge diff-status", text: status }));
    }
    statsGroup.appendChild(el(doc, "span", { class: "diff-additions", text: `+${additions}` }));
    statsGroup.appendChild(el(doc, "span", { class: "diff-deletions", text: `-${deletions}` }));
    summary.appendChild(pathGroup);
    summary.appendChild(statsGroup);
    details.appendChild(summary);
    if (untracked) {
      details.appendChild(
        el(doc, "div", {
          class: "diff-untracked",
          text: "未跟踪文件（安全策略不展示正文）",
        }),
      );
    } else if (patch) {
      details.appendChild(renderPatchLines(doc, patch));
    } else {
      details.appendChild(el(doc, "div", { class: "diff-empty-file", text: "无文本差异" }));
    }
    container.appendChild(details);
  });
  return container;
}
