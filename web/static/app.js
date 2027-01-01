import { h, icon, githubIcon } from "./dom.js";
import { api, setAuthLost, field, current, href, DOCS_URL, REPO_URL, AUTHOR_URL, badge, toast } from "./lib.js";
import * as pages from "./pages.js";
import { servers } from "./servers.js";
import { dashboard } from "./dashboard.js";
import { uptime } from "./uptime.js";
import { apps } from "./apps.js";
import { activity } from "./activity.js";
import { storage } from "./storage.js";
import { memory } from "./memory.js";
import { services } from "./services.js";
import { backups } from "./backups.js";

const root = document.getElementById("app");

// Pages about one server live at #/<server-id>/<page>; the rest at #/<page>.
const NODE_ROUTES = {
  overview: ["Overview", pages.overview],
  containers: ["Containers", pages.containers],
  memory: ["Memory", memory],
  services: ["Services", services],
  storage: ["Storage", storage],
  backups: ["Backups", backups],
  domains: ["Domains", pages.domains],
  nginx: ["Nginx", pages.nginx],
  alerts: ["Alerts", pages.alerts],
};
const GLOBAL_ROUTES = {
  dashboard: ["Dashboard", dashboard],
  uptime: ["Uptime", uptime],
  servers: ["Servers", servers],
  apps: ["Apps", apps],
  "all-domains": ["All domains", pages.allDomains, "domains"], // #/domains is an old link to the core's own
  activity: ["Activity", activity],
  settings: ["Settings", pages.settings],
};

let session = null;
let cleanup = null;
let serverList = [];

function brand(host) {
  return h("div", { class: "brand" }, h("img", { class: "brand-mark", src: "favicon.svg", alt: "" }),
    h("div", {}, h("div", { class: "brand-name" }, "MG Server Gate"), host));
}

function footer() {
  const ext = { target: "_blank", rel: "noopener noreferrer" };
  return h("footer", { class: "foot" },
    h("span", {}, "Created by ", h("a", { href: AUTHOR_URL, ...ext }, "Magdy Elsayyad")),
    h("a", { class: "foot-repo", href: REPO_URL, ...ext }, githubIcon(), "Contribute on GitHub"));
}

// ---- sign-in screens --------------------------------------------------------------

function authScreen(...content) {
  cleanup?.(); cleanup = null;
  stopServerPoll();
  root.replaceChildren(h("div", { class: "auth" }, h("div", { class: "card" }, brand(), content), footer()));
}

function loginScreen() {
  const user = h("input", { autocomplete: "username", required: true });
  const pw = h("input", { type: "password", autocomplete: "current-password", required: true });
  const err = h("div", { class: "error-text", role: "alert" });
  const btn = h("button", { class: "primary", type: "submit" }, "Sign in");
  // Shown once the gate asks for it: the password was right and two-factor is on.
  const code = h("input", { autocomplete: "one-time-code", autocapitalize: "off", spellcheck: "false", maxlength: "40" });
  const codeBox = field("Two-factor code", code, "6 digits from your authenticator app, or a recovery code");
  codeBox.hidden = true;
  const f = h("form", { class: "form" }, h("h1", {}, "Sign in"), field("Username", user), field("Password", pw), codeBox, err, btn);
  f.addEventListener("submit", async e => {
    e.preventDefault(); err.textContent = ""; btn.disabled = true;
    try {
      await api.post("/api/login", { username: user.value.trim(), password: pw.value, code: code.value.trim() });
      start();
    } catch (ex) {
      btn.disabled = false;
      err.textContent = ex.message;
      if (ex.body?.needCode) {
        if (codeBox.hidden && ex.status === 401) err.textContent = ""; // nothing went wrong yet: the field says what to do
        codeBox.hidden = false; code.focus(); code.select(); return;
      }
      pw.select();
    }
  });
  authScreen(f);
  user.focus();
}

// ---- shell -------------------------------------------------------------------------

let navLinks = {}, hostEl = null, alertCount = null, switcher = null, offlineBox = null, serverTimer = null, serverBar = null;

function shell() {
  navLinks = {};
  const link = (k, label, ic = k) => { const a = h("a", { href: "#/" + k }, icon(ic), label); navLinks[k] = a; return a; };
  switcher = h("select", { "aria-label": "Server", class: "switcher", onchange: e => { location.hash = `#/${encodeURIComponent(e.target.value)}/${currentPage()}`; } });
  const nodeNav = h("nav", { class: "nav", "aria-label": "This server" }, Object.entries(NODE_ROUTES).map(([k, [label]]) => link(k, label)));
  const globalNav = h("nav", { class: "nav", "aria-label": "Gate" }, Object.entries(GLOBAL_ROUTES).map(([k, [label, , ic]]) => link(k, label, ic)));
  alertCount = h("span", { class: "count", hidden: true });
  navLinks.alerts.append(alertCount);
  hostEl = h("div", { class: "brand-host" });
  offlineBox = h("div", { class: "offline", role: "status" });
  serverBar = buildServerBar();
  const main = h("main", { id: "main" });
  const logout = h("button", { class: "sm", type: "button", onclick: async () => { await api.post("/api/logout").catch(() => {}); start(); } }, "Sign out");
  root.replaceChildren(h("div", { class: "shell" },
    h("aside", { class: "side" }, brand(hostEl),
      h("div", { class: "nav-label" }, "Server"), nodeNav,
      h("div", { class: "nav-label" }, "Gate"), globalNav,
      h("nav", { class: "nav", "aria-label": "Help" },
        h("a", { href: DOCS_URL, target: "_blank", rel: "noopener noreferrer" }, icon("docs"), "Docs")),
      h("div", { class: "side-foot" }, h("div", {}, `Signed in as ${session.user}`), logout, h("div", {}, session.version))),
    h("div", { class: "main-col" }, serverBar, offlineBox, main, footer())));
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
  renderServerBar(s);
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

function serverState(s) {
  if (!s) return badge("idle", "Unknown");
  if (s.local) return badge("good", "Core");
  if (s.status.online) return badge("good", "Online");
  if (s.status.paired) return badge("critical", "Offline");
  return badge("warning", "Not linked");
}

// The bar on top of every server page: which server this is, its address, its state,
// and the switch to another one. Built once; the poll only updates its text, so an open
// dropdown stays open.
let barName = null, barIp = null, barIpText = null, barState = null;

function buildServerBar() {
  barName = h("span", { class: "server-name" });
  barIpText = h("span", { class: "mono" });
  const copy = h("button", { class: "ghost sm icon-only", type: "button", title: "Copy IP",
    onclick: async () => {
      try { await navigator.clipboard.writeText(barIpText.textContent); toast("Copied"); }
      catch { toast("Your browser blocked copying: select the text and copy it by hand", "error"); }
    } }, icon("copy"));
  barIp = h("span", { class: "server-ip", hidden: true }, barIpText, copy);
  barState = h("span", {});
  return h("header", { class: "server-bar", "aria-label": "Server" },
    h("div", { class: "server-id" }, barName, barIp, barState),
    h("span", { class: "spacer" }), switcher);
}

function renderServerBar(s) {
  if (!barName) return;
  const ip = s?.address || "";
  barName.textContent = s?.name || current.id;
  barIpText.textContent = ip;
  barIp.hidden = !ip;
  barIp.querySelector("button").setAttribute("aria-label", `Copy ${ip}`);
  barState.replaceChildren(serverState(s));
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
  if (serverBar) serverBar.hidden = !!r.global;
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
