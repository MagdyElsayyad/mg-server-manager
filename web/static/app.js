import { h, icon } from "./dom.js";
import { api, setAuthLost, field, current, href, DOCS_URL } from "./lib.js";
import * as pages from "./pages.js";
import { servers } from "./servers.js";
import { dashboard } from "./dashboard.js";
import { apps } from "./apps.js";
import { storage } from "./storage.js";

const root = document.getElementById("app");

// Pages about one server live at #/<server-id>/<page>; the rest at #/<page>.
const NODE_ROUTES = {
  overview: ["Overview", pages.overview],
  containers: ["Containers", pages.containers],
  storage: ["Storage", storage],
  domains: ["Domains", pages.domains],
  nginx: ["Nginx", pages.nginx],
  alerts: ["Alerts", pages.alerts],
};
const GLOBAL_ROUTES = {
  dashboard: ["Dashboard", dashboard],
  servers: ["Servers", servers],
  apps: ["Apps", apps],
  settings: ["Settings", pages.settings],
};

let session = null;
let cleanup = null;
let serverList = [];

function brand(host) {
  return h("div", { class: "brand" }, h("div", { class: "brand-mark" }, icon("gate")),
    h("div", {}, h("div", { class: "brand-name" }, "MG Server Gate"), host ? h("div", { class: "brand-host" }, host) : null));
}

// ---- sign-in screens --------------------------------------------------------------

function authScreen(...content) {
  cleanup?.(); cleanup = null;
  stopServerPoll();
  root.replaceChildren(h("div", { class: "auth" }, h("div", { class: "card" }, brand(), content)));
}

function loginScreen() {
  const user = h("input", { autocomplete: "username", required: true });
  const pw = h("input", { type: "password", autocomplete: "current-password", required: true });
  const err = h("div", { class: "error-text", role: "alert" });
  const btn = h("button", { class: "primary", type: "submit" }, "Sign in");
  const f = h("form", { class: "form" }, h("h1", {}, "Sign in"), field("Username", user), field("Password", pw), err, btn);
  f.addEventListener("submit", async e => {
    e.preventDefault(); err.textContent = ""; btn.disabled = true;
    try {
      await api.post("/api/login", { username: user.value.trim(), password: pw.value });
      start();
    } catch (ex) {
      btn.disabled = false;
      err.textContent = ex.message;
      pw.select();
    }
  });
  authScreen(f);
  user.focus();
}

// ---- shell -------------------------------------------------------------------------

let navLinks = {}, hostEl = null, alertCount = null, switcher = null, offlineBox = null, serverTimer = null;

function shell() {
  navLinks = {};
  const link = (k, label) => { const a = h("a", { href: "#/" + k }, icon(k), label); navLinks[k] = a; return a; };
  switcher = h("select", { "aria-label": "Server", class: "switcher", onchange: e => { location.hash = `#/${encodeURIComponent(e.target.value)}/${currentPage()}`; } });
  const nodeNav = h("nav", { class: "nav", "aria-label": "This server" }, Object.entries(NODE_ROUTES).map(([k, [label]]) => link(k, label)));
  const globalNav = h("nav", { class: "nav", "aria-label": "Gate" }, Object.entries(GLOBAL_ROUTES).map(([k, [label]]) => link(k, label)));
  alertCount = h("span", { class: "count", hidden: true });
  navLinks.alerts.append(alertCount);
  hostEl = h("div", { class: "brand-host" });
  offlineBox = h("div", { class: "offline", role: "status" });
  const main = h("main", { id: "main" });
  const logout = h("button", { class: "sm", type: "button", onclick: async () => { await api.post("/api/logout").catch(() => {}); start(); } }, "Sign out");
  root.replaceChildren(h("div", { class: "shell" },
    h("aside", { class: "side" }, h("div", { class: "brand" }, h("div", { class: "brand-mark" }, icon("gate")),
      h("div", {}, h("div", { class: "brand-name" }, "MG Server Gate"), hostEl)),
      h("div", { class: "nav-label" }, "Server"), switcher, nodeNav,
      h("div", { class: "nav-label" }, "Gate"), globalNav,
      h("nav", { class: "nav", "aria-label": "Help" },
        h("a", { href: DOCS_URL, target: "_blank", rel: "noopener noreferrer" }, icon("docs"), "Docs")),
      h("div", { class: "side-foot" }, h("div", {}, `Signed in as ${session.user}`), logout, h("div", {}, session.version))),
    h("div", { class: "main-col" }, offlineBox, main)));
  startServerPoll();
  return main;
}

function stopServerPoll() { clearTimeout(serverTimer); serverTimer = null; }

function startServerPoll() {
  stopServerPoll();
  const tick = async () => {
    try { await refreshServers(); } catch { /* the page shows its own errors */ }
    serverTimer = setTimeout(tick, 15000);
  };
  tick();
}

async function refreshServers() {
  const r = await api.get("/api/servers");
  serverList = r.servers;
  renderSwitcher();
}

function renderSwitcher() {
  if (!switcher) return;
  const known = serverList.some(s => s.id === current.id);
  const opts = serverList.map(s => {
    const state = s.local ? "" : s.status.online ? "" : s.status.paired ? " (offline)" : " (not linked)";
    return h("option", { value: s.id }, (s.local ? s.name + " · core" : s.name) + state);
  });
  if (!known) opts.push(h("option", { value: current.id }, "Unknown server"));
  switcher.replaceChildren(...opts);
  switcher.value = current.id;
  const s = serverList.find(x => x.id === current.id);
  current.name = s?.name || "";
  if (!offlineBox) return;
  if (!known && serverList.length) {
    offlineBox.replaceChildren(h("div", { class: "callout critical" }, h("p", {}, "This server is not in the core's list. "), h("a", { href: "#/servers" }, "Open Servers")));
  } else if (s && !s.local && !s.status.online) {
    offlineBox.replaceChildren(h("div", { class: "callout critical" },
      h("h3", {}, s.status.paired ? `${s.name} is unreachable` : `${s.name} is not linked yet`),
      s.status.error ? h("p", {}, s.status.error) : h("p", {}, "Waiting for the first contact…"),
      s.status.lastSeen ? h("p", { class: "muted small" }, `Last seen ${new Date(s.status.lastSeen).toLocaleString()}`) : null,
      h("a", { href: "#/servers" }, "Open Servers")));
  } else {
    offlineBox.replaceChildren();
  }
}

const app = {
  get user() { return session?.user; },
  setHost(n) { if (hostEl && n) { hostEl.textContent = n; document.title = `${n} · MG Server Gate`; } },
  setAlertCount(n) { if (alertCount) { alertCount.textContent = String(n); alertCount.hidden = !n; } },
  refreshServers: () => refreshServers().catch(() => {}),
  get servers() { return serverList; },
};

let page = "overview";
function currentPage() { return NODE_ROUTES[page] ? page : "overview"; }

function parse() {
  const parts = location.hash.replace(/^#\/?/, "").split("/").filter(Boolean).map(decodeURIComponent);
  if (!parts.length) return { global: "dashboard" };
  if (parts.length === 1 && GLOBAL_ROUTES[parts[0]]) return { global: parts[0] };
  // One app on its own page: #/apps/<app-id>.
  if (parts.length === 2 && parts[0] === "apps" && /^[a-z0-9]{4,32}$/.test(parts[1])) return { global: "apps", arg: parts[1] };
  if (parts.length === 1 && NODE_ROUTES[parts[0]]) return { sid: "local", page: parts[0] }; // old links
  if (parts.length >= 2 && /^[a-zA-Z0-9_-]{1,32}$/.test(parts[0])) return { sid: parts[0], page: NODE_ROUTES[parts[1]] ? parts[1] : "overview" };
  return { sid: "local", page: "overview" };
}

function route() {
  if (!session?.authenticated) return;
  const r = parse();
  let main = document.getElementById("main");
  if (!main) main = shell();
  const changed = r.sid && r.sid !== current.id;
  if (r.sid) { current.id = r.sid; page = r.page; }
  if (changed) { app.setAlertCount(0); hostEl.textContent = ""; renderSwitcher(); }
  // Node links point at the current server; the active one is marked.
  for (const k of Object.keys(NODE_ROUTES)) navLinks[k].setAttribute("href", href(k));
  const key = r.global || r.page;
  Object.entries(navLinks).forEach(([k, a]) => k === key ? a.setAttribute("aria-current", "page") : a.removeAttribute("aria-current"));
  if (offlineBox) offlineBox.hidden = !!r.global;
  cleanup?.();
  main.replaceChildren();
  main.scrollTop = 0;
  const fn = r.global ? GLOBAL_ROUTES[r.global][1] : NODE_ROUTES[r.page][1];
  cleanup = fn(main, app, r.arg) || null;
  if (!r.global) {
    renderSwitcher();
    api.get(`/api/s/${encodeURIComponent(current.id)}/overview`).then(o => { app.setHost(o.host.hostname); app.setAlertCount(o.alerts.length); }).catch(() => {});
  }
  main.focus?.();
}

async function start() {
  try {
    session = await api.get("/api/session");
  } catch (e) {
    authScreen(h("p", {}, "The gate is not responding: " + e.message), h("button", { type: "button", onclick: start }, "Try again"));
    return;
  }
  if (!session.authenticated) return loginScreen();
  root.replaceChildren();
  route();
}

setAuthLost(() => start());
window.addEventListener("hashchange", route);
start();
