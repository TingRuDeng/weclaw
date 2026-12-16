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
    if ((char === "*" || char === "_") && source[index + 1] !== char) {
      const close = source.indexOf(char, index + 1);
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
  const copyButton = el(doc, "button", {
    class: "code-copy",
    text: "复制",
    attrs: { type: "button", "aria-label": "复制代码" },
  });
  copyButton.addEventListener("click", async () => {
    try {
      if (typeof options.copyText === "function") {
        await options.copyText(codeText);
      } else if (typeof globalThis.navigator?.clipboard?.writeText === "function") {
        await globalThis.navigator.clipboard.writeText(codeText);
      }
      copyButton.textContent = "已复制";
    } catch {
      copyButton.textContent = "复制失败";
    }
  });
  header.appendChild(copyButton);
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
        /^\s*([-*+]|\d+\.)\s+/.test(current)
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
  for (const line of lines) {
    let lineClass = "diff-line diff-line-context";
    if (line.startsWith("+++") || line.startsWith("---") || line.startsWith("@@")) {
      lineClass = "diff-line diff-line-meta";
    } else if (line.startsWith("+")) {
      lineClass = "diff-line diff-line-add";
    } else if (line.startsWith("-")) {
      lineClass = "diff-line diff-line-del";
    }
    container.appendChild(el(doc, "div", { class: lineClass, text: line }));
  }
  return container;
}

export function renderDiff(doc, diff) {
  const payload = diff && typeof diff === "object" ? diff : {};
  const container = el(doc, "div", { class: "diff-view" });
  const header = el(doc, "div", { class: "diff-header" });
  header.appendChild(el(doc, "span", { class: "badge diff-mode-badge", text: diffModeLabel(payload.diffMode) }));
  if (payload.truncated) {
    header.appendChild(el(doc, "span", { class: "diff-truncated", text: "Diff 已截断，仅展示部分内容" }));
  }
  container.appendChild(header);
  const files = Array.isArray(payload.files) ? payload.files : [];
  if (files.length === 0) {
    container.appendChild(el(doc, "p", { class: "empty-hint", text: "没有可展示的改动" }));
    return container;
  }
  files.forEach((file, index) => {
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
    const details = el(doc, "details", {
      class: "diff-file",
      props: { open: index === 0 },
    });
    const summary = el(doc, "summary", { class: "diff-file-summary" });
    summary.appendChild(el(doc, "span", { class: "diff-path", text: pathValue }));
    if (oldPath && oldPath !== pathValue) {
      summary.appendChild(el(doc, "span", { class: "diff-old-path", text: `← ${oldPath}` }));
    }
    if (status) {
      summary.appendChild(el(doc, "span", { class: "badge diff-status", text: status }));
    }
    summary.appendChild(el(doc, "span", { class: "diff-additions", text: `+${additions}` }));
    summary.appendChild(el(doc, "span", { class: "diff-deletions", text: `-${deletions}` }));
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
