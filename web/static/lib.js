import { h, icon } from "./dom.js";

// ---- API ---------------------------------------------------------------------

export class ApiError extends Error {
  constructor(status, body) {
    super(body?.error || `Request failed (HTTP ${status})`);
    this.status = status;
    this.body = body || {};
  }
}

let onAuthLost = () => {};
// Sets what happens when the session is gone; returns the previous handler.
export function setAuthLost(fn) { const prev = onAuthLost; onAuthLost = fn; return prev; }

async function request(method, path, body, raw) {
  const opts = { method, headers: {}, credentials: "same-origin" };
  if (method !== "GET") opts.headers["X-Gate"] = "1";
  if (body !== undefined) {
    opts.headers["Content-Type"] = "application/json";
    opts.body = JSON.stringify(body);
  }
  const res = await fetch(path, opts);
  if (raw && res.ok) return res;
  const isJSON = (res.headers.get("Content-Type") || "").includes("json");
  const data = isJSON ? await res.json().catch(() => ({})) : await res.text();
  if (!res.ok) {
    const err = new ApiError(res.status, isJSON ? data : { error: String(data).trim() || res.statusText });
    if (res.status === 401 && !path.startsWith("/api/login")) onAuthLost(err);
    throw err;
  }
  return data;
}

export const api = {
  get: p => request("GET", p),
  text: p => request("GET", p),
  post: (p, b = {}) => request("POST", p, b),
  put: (p, b) => request("PUT", p, b),
  del: p => request("DELETE", p),
  stream: p => request("GET", p, undefined, true),
};

// ---- current server ------------------------------------------------------------
// Everything about one server goes through /api/s/<id>/…: "local" is the core's own
// server, any other id is an agent the core forwards the call to.

export const current = { id: "local", name: "" };
export const nodePath = p => `/api/s/${encodeURIComponent(current.id)}${p}`;
// The same calls for one fixed server, whichever one is current.
export const nodeOf = id => {
  const path = p => `/api/s/${encodeURIComponent(id)}${p}`;
  return {
    get: p => api.get(path(p)),
    post: (p, b = {}) => api.post(path(p), b),
    put: (p, b) => api.put(path(p), b),
    del: p => api.del(path(p)),
  };
};
export const node = {
  get: p => api.get(nodePath(p)),
  text: p => api.text(nodePath(p)),
  post: (p, b = {}) => api.post(nodePath(p), b),
  put: (p, b) => api.put(nodePath(p), b),
  del: p => api.del(nodePath(p)),
};
// Hash link to a page of the current server.
export const href = page => `#/${encodeURIComponent(current.id)}/${page}`;

// ---- formatting ----------------------------------------------------------------

const KB = 1024;
export function bytes(n, compact) {
  if (n == null || isNaN(n)) return "–";
  const u = ["B", "KB", "MB", "GB", "TB"];
  let i = 0;
  while (Math.abs(n) >= KB && i < u.length - 1) { n /= KB; i++; }
  const d = compact ? (n >= 10 || i === 0 ? 0 : 1) : (n >= 100 || i === 0 ? 0 : 1);
  return `${n.toFixed(d)} ${u[i]}`;
}
export const rate = (n, compact) => bytes(n, compact) + "/s";
export const pct = (n, compact) => (n == null ? "–" : `${n.toFixed(compact || n >= 10 ? 0 : 1)}%`);
export function duration(sec) {
  sec = Math.floor(sec);
  const d = Math.floor(sec / 86400), hh = Math.floor((sec % 86400) / 3600), m = Math.floor((sec % 3600) / 60);
  if (d) return `${d}d ${hh}h`;
  if (hh) return `${hh}h ${m}m`;
  return `${m}m`;
}
export function ago(ts) {
  const t = typeof ts === "number" ? ts * 1000 : Date.parse(ts);
  if (!t || t < 0 || isNaN(t)) return "–";
  const s = (Date.now() - t) / 1000;
  if (s < 60) return "just now";
  if (s < 3600) return `${Math.floor(s / 60)} min ago`;
  if (s < 86400) return `${Math.floor(s / 3600)} h ago`;
  return `${Math.floor(s / 86400)} days ago`;
}
export function daysLeft(iso) {
  const t = Date.parse(iso);
  if (!t || new Date(t).getFullYear() < 2000) return null;
  return Math.floor((t - Date.now()) / 86400000);
}
export const stripAnsi = s => s.replace(/\x1b\[[0-9;?]*[ -/]*[@-~]/g, "");

// ---- feedback ------------------------------------------------------------------

export const DOCS_URL = "https://mg-sm-docs.vercel.app/";
export const REPO_URL = "https://github.com/MagdyElsayyad/mg-server-manager";
export const AUTHOR_URL = "https://www.linkedin.com/in/magdy-elsayyad-14a086193/";

// A button that opens the docs in a new tab.
export function docsLink(label = "Read the docs", cls = "btn") {
  return h("a", { class: cls + " docs-link", href: DOCS_URL, target: "_blank", rel: "noopener noreferrer" }, icon("docs"), label);
}

const toastBox = h("div", { class: "toasts", role: "status", "aria-live": "polite" });
document.body.append(toastBox);

export function toast(msg, kind = "ok") {
  const t = h("div", { class: "toast" + (kind === "error" ? " error" : "") },
    h("div", { class: "toast-body" }, h("div", {}, msg), docsLink("Read the docs", "btn sm ghost")));
  toastBox.append(t);
  setTimeout(() => t.remove(), kind === "error" ? 9000 : 4000);
}

export function fail(err) {
  toast(err?.body?.output ? `${err.message}: ${err.body.output.split("\n")[0]}` : err.message || String(err), "error");
}

// Disable a button while its action runs.
export async function busy(btn, fn) {
  btn.disabled = true;
  try { return await fn(); } finally { btn.disabled = false; }
}

export function confirmDialog({ title, body, confirm = "Confirm", danger = false }) {
  return new Promise(resolve => {
    const ok = h("button", { class: danger ? "danger solid" : "primary", type: "button" }, confirm);
    const cancel = h("button", { type: "button" }, "Cancel");
    const dlg = h("dialog", { class: "modal" },
      h("div", { class: "panel" }, h("h2", {}, title), body ? h("p", {}, body) : null,
        h("div", { class: "form-actions" }, docsLink("Read the docs", "btn ghost"), h("span", { class: "spacer" }), cancel, ok)));
    const done = v => { dlg.close(); dlg.remove(); resolve(v); };
    ok.onclick = () => done(true);
    cancel.onclick = () => done(false);
    dlg.addEventListener("cancel", e => { e.preventDefault(); done(false); });
    document.body.append(dlg);
    dlg.showModal();
    cancel.focus();
  });
}

export function drawer(title, ...content) {
  const closeBtn = h("button", { class: "ghost icon", type: "button", "aria-label": "Close" }, icon("close"));
  const head = h("h2", {}, title);
  const body = h("div", { class: "panel-body" }, content);
  const dlg = h("dialog", { class: "drawer" }, h("div", { class: "panel" }, h("div", { class: "panel-head" }, head, closeBtn), body));
  const cleanups = [];
  const close = () => { cleanups.forEach(f => f()); dlg.close(); dlg.remove(); };
  closeBtn.onclick = close;
  dlg.addEventListener("cancel", e => { e.preventDefault(); close(); });
  dlg.addEventListener("click", e => { if (e.target === dlg) close(); });
  document.body.append(dlg);
  dlg.showModal();
  return { body, head, close, onClose: f => cleanups.push(f) };
}

export function badge(kind, text) { return h("span", { class: "badge " + kind }, text); }

export function empty(title, text, action) {
  return h("div", { class: "empty" }, h("strong", {}, title), text ? h("div", {}, text) : null, action);
}

export function field(label, input, hint) {
  return h("label", { class: "field" }, h("span", {}, label, hint ? h("span", { class: "hint" }, " · " + hint) : null), input);
}

export function check(label, input, hint) {
  return h("label", { class: "check" }, input, h("span", {}, label, hint ? h("span", { class: "hint" }, hint) : null));
}

export function meterClass(v, warn = 75, crit = 90) {
  return v >= crit ? "critical" : v >= warn ? "warning" : "";
}

export function meter(v, warn, crit) {
  const fill = h("span", { class: meterClass(v, warn, crit) });
  fill.style.width = Math.max(0, Math.min(100, v || 0)) + "%";
  return h("div", { class: "meter", role: "meter", "aria-valuemin": "0", "aria-valuemax": "100", "aria-valuenow": String(Math.round(v || 0)) }, fill);
}

// Poll fn every ms while the page is visible; returns a stop function.
export function poll(fn, ms) {
  let timer = null, stopped = false;
  const tick = async () => {
    if (stopped) return;
    if (!document.hidden) { try { await fn(); } catch (e) { if (!(e instanceof ApiError && e.status === 401)) console.warn(e); } }
    if (!stopped) timer = setTimeout(tick, ms);
  };
  tick();
  return () => { stopped = true; clearTimeout(timer); };
}

// Read a streaming text response into a <pre>, keeping the last maxLines lines.
export async function streamInto(pre, path, signal, maxLines = 4000) {
  const res = await fetch(path, { credentials: "same-origin", signal });
  if (!res.ok) {
    const b = await res.json().catch(() => ({}));
    throw new ApiError(res.status, b);
  }
  const reader = res.body.getReader();
  const dec = new TextDecoder();
  let pending = "";
  for (;;) {
    const { value, done } = await reader.read();
    if (done) break;
    const nearBottom = pre.scrollHeight - pre.scrollTop - pre.clientHeight < 40;
    pending += dec.decode(value, { stream: true });
    const text = stripAnsi(pending);
    pending = "";
    pre.append(document.createTextNode(text));
    if (pre.childNodes.length > 200) {
      const lines = pre.textContent.split("\n");
      pre.textContent = lines.slice(-maxLines).join("\n");
    }
    if (nearBottom) pre.scrollTop = pre.scrollHeight;
  }
}
