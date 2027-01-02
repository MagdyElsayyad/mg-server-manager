import { h, icon } from "./dom.js";
import { dnsProof } from "./wildcard.js";
import { createChart } from "./chart.js";
import { imageUpdates } from "./images.js";
import {
  api, node, nodeOf, nodePath, href, current, ApiError, bytes, rate, pct, duration, ago, daysLeft, toast, fail, busy, confirmDialog, drawer, badge,
  empty, field, check, meter, poll,
} from "./lib.js";
import { peaksCard, containerPeaks, clearContainerPeaks } from "./peaks.js";
import { twoFactorCard, codeField } from "./twofactor.js";
import { serverApps } from "./apps.js";
import { logView } from "./logfilter.js";
import { composeButton } from "./compose.js";

const RANGES = [["1h", "1 hour"], ["6h", "6 hours"], ["24h", "24 hours"], ["168h", "7 days"]];

function segmented(options, value, onChange) {
  const el = h("div", { class: "seg", role: "group" });
  const render = v => el.replaceChildren(...options.map(([k, label]) =>
    h("button", { type: "button", "aria-pressed": String(k === v), onclick: () => { render(k); onChange(k); } }, label)));
  render(value);
  return el;
}

function pageHead(title, sub, ...right) {
  return h("div", { class: "page-head" }, h("h1", {}, title), sub ? h("span", { class: "sub" }, sub) : null,
    h("span", { class: "spacer" }), right);
}

function ctrState(c) {
  if (c.state === "running") {
    if (c.health === "unhealthy") return badge("critical", "Unhealthy");
    if (c.health === "starting") return badge("warning", "Starting");
    return badge("good", c.health === "healthy" ? "Healthy" : "Running");
  }
  if (c.state === "restarting") return badge("serious", "Restarting");
  if (c.state === "paused") return badge("warning", "Paused");
  const code = /Exited \((\d+)\)/.exec(c.status || "");
  if (code && code[1] !== "0") return badge("critical", `Exited (${code[1]})`);
  return badge("idle", c.state === "created" ? "Created" : "Stopped");
}

// ---- Overview -------------------------------------------------------------------

export function overview(root, app) {
  let range = "1h";
  const tiles = h("div", { class: "grid grid-4" });
  const alertsBox = h("div", {});
  const charts = {
    cpu: createChart({ title: "CPU", series: [{ name: "CPU" }], format: pct, fixedMax: 100 }),
    mem: createChart({ title: "Memory", series: [{ name: "Memory" }], format: pct, fixedMax: 100 }),
    net: createChart({ title: "Network", series: [{ name: "In" }, { name: "Out" }], format: rate }),
    disk: createChart({ title: "Disk I/O", series: [{ name: "Read" }, { name: "Write" }], format: rate }),
  };
  const chartGrid = h("div", { class: "grid grid-2" }, Object.values(charts).map(c => h("div", { class: "card" }, c.el)));
  const rangeSeg = segmented(RANGES, range, v => { range = v; loadCharts(); });
  const sid = current.id;
  const server = () => app.servers.find(s => s.id === sid) || { id: sid, name: current.name || sid };
  // An unreachable server is explained by the request's own error.
  const peaks = peaksCard(() => [server()], () => true, { single: true });
  const apps = serverApps(sid);
  root.append(h("div", { class: "page" },
    pageHead("Overview", null),
    alertsBox, tiles, apps.el,
    h("div", { class: "row" }, h("span", { class: "muted small" }, "History"), rangeSeg),
    chartGrid, peaks.el));

  function tile(label, value, unit, foot, bar) {
    return h("div", { class: "card tile" }, h("div", { class: "tile-label" }, label),
      h("div", { class: "tile-value" }, value, unit ? h("small", {}, unit) : null), bar || null,
      foot ? h("div", { class: "tile-foot" }, foot) : null);
  }

  async function load() {
    const o = await node.get("/overview");
    const x = o.host;
    app.setHost(x.hostname);
    app.setAlertCount(o.alerts.length);
    const c = o.containers, d = o.domains;
    tiles.replaceChildren(
      tile("CPU", pct(x.cpu), null, `${x.cpus} cores · load ${x.load1.toFixed(2)} / ${x.load5.toFixed(2)} / ${x.load15.toFixed(2)}`, meter(x.cpu)),
      tile("Memory", bytes(x.memUsed), `of ${bytes(x.memTotal)}`, `${pct(x.memPct)} used${x.swapTotal ? ` · swap ${bytes(x.swapUsed)}` : ""}`, meter(x.memPct)),
      tile("Disk", x.diskTotal ? bytes(x.diskUsed) : "–", x.diskTotal ? `of ${bytes(x.diskTotal)}` : null,
        x.diskTotal ? `${pct(x.diskPct)} used` : "Mount the host root at /host/root to see disk usage", x.diskTotal ? meter(x.diskPct, 75, 85) : null),
      tile("Network", rate(x.netRx), "in", `${rate(x.netTx)} out`),
      tile("Containers", String(c.running), `of ${c.total} running`,
        c.error ? c.error : c.unhealthy ? `${c.unhealthy} unhealthy · ${c.stopped} stopped` : `${c.stopped} stopped`),
      tile("Domains", String(d.enabled), `of ${d.total} live`, d.certIssues ? `${d.certIssues} need certificate attention` : `${d.https} with HTTPS`),
      tile("Uptime", x.uptime ? duration(x.uptime) : "–", null, x.kernel ? `Kernel ${x.kernel}` : null),
      tile(current.id === "local" ? "Gate itself" : "Agent itself", bytes(o.gate.rss), "RAM", `${o.gate.version} · up ${duration(o.gate.uptime)}`),
    );
    alertsBox.replaceChildren(o.alerts.length
      ? h("div", { class: "callout critical" }, h("h3", {}, `${o.alerts.length} active alert${o.alerts.length > 1 ? "s" : ""}`),
        o.alerts.map(a => h("p", {}, a.message, h("span", { class: "muted" }, ` · since ${ago(a.since)}`))),
        h("a", { href: href("alerts") }, "View alerts"))
      : "");
  }

  async function loadCharts() {
    chartGrid.classList.add("loading");
    try {
      const m = await node.get("/metrics/host?range=" + range);
      const p = m.points, t = p.map(r => r[0]), col = i => p.map(r => r[i + 1]);
      const last = p[p.length - 1];
      charts.cpu.update(t, [col(0)], last ? pct(last[1]) + " now" : "");
      charts.mem.update(t, [col(1)], last ? pct(last[2]) + " now" : "");
      charts.net.update(t, [col(5), col(6)], last ? `${rate(last[6])} in · ${rate(last[7])} out` : "");
      charts.disk.update(t, [col(7), col(8)], last ? `${rate(last[8])} read · ${rate(last[9])} write` : "");
    } finally { chartGrid.classList.remove("loading"); }
  }

  const s1 = poll(load, 15000);
  const s2 = poll(loadCharts, 30000);
  const s3 = poll(peaks.refresh, 60000);
  return () => { s1(); s2(); s3(); apps.destroy(); peaks.destroy(); Object.values(charts).forEach(c => c.destroy()); };
}

// ---- Containers -------------------------------------------------------------------

export function containers(root) {
  let filter = "all", q = "", list = [];
  const body = h("tbody", {});
  const countEl = h("span", { class: "sub" });
  const search = h("input", { type: "search", placeholder: "Filter by name or image", "aria-label": "Filter containers", oninput: e => { q = e.target.value.toLowerCase(); render(); } });
  search.style.width = "240px";
  const images = imageUpdates();

  root.append(h("div", { class: "page" },
    pageHead("Containers", null, search, segmented([["all", "All"], ["running", "Running"], ["stopped", "Stopped"]], filter, v => { filter = v; render(); }),
      h("button", { type: "button", class: "ghost sm", title: "Clear the recorded peaks of every container on this server", onclick: e => clearContainerPeaks(e.currentTarget) }, "Clear peaks")),
    images.el,
    countEl,
    h("div", { class: "card table-wrap" }, h("table", {},
      h("thead", {}, h("tr", {}, h("th", {}, "Container"), h("th", {}, "State"), h("th", { class: "num" }, "CPU"),
        h("th", { class: "num" }, "Memory"), h("th", {}, "Ports"), h("th", {}, "Domains"), h("th", {}, h("span", { hidden: true }, "Actions")))),
      body)),
    h("div", { class: "card row" }, h("span", { class: "muted" }, "Disk used by each container, image and volume, and cleaning up what nothing uses:"), h("a", { href: href("storage") }, "Storage"))));

  async function load() {
    list = await node.get("/containers");
    render();
  }

  function render() {
    const rows = list.filter(c => (filter === "all" || (filter === "running" ? c.state === "running" : c.state !== "running")) &&
      (!q || c.name.toLowerCase().includes(q) || c.image.toLowerCase().includes(q)));
    countEl.textContent = `${list.filter(c => c.state === "running").length} running of ${list.length}`;
    if (!rows.length) {
      body.replaceChildren(h("tr", {}, h("td", { colspan: "7" }, empty(list.length ? "No containers match" : "No containers yet", list.length ? "Change the filter." : null))));
      return;
    }
    const out = [];
    let group = null;
    for (const c of rows) {
      const g = c.project || "Standalone";
      if (g !== group) { group = g; out.push(h("tr", { class: "group" }, h("td", { colspan: "7" }, g, c.project ? [" ", composeButton(g)] : null))); }
      out.push(row(c));
    }
    body.replaceChildren(...out);
  }

  function row(c) {
    const running = c.state === "running";
    const act = (name, label, cls, fn) => h("button", { class: "ghost icon sm " + (cls || ""), type: "button", title: label, "aria-label": `${label} ${c.name}`, onclick: e => busy(e.currentTarget, fn) }, icon(name));
    const ports = c.ports.filter(p => p.Type === "tcp").map(p => h("span", { class: "chip" }, p.PublicPort ? `${p.PublicPort}→${p.PrivatePort}` : String(p.PrivatePort)));
    return h("tr", {},
      h("td", {}, h("div", { class: "cell-main" }, c.name, c.self ? h("span", { class: "muted" }, current.id === "local" ? " · this gate" : " · the agent") : null, c.nginx ? h("span", { class: "muted" }, current.id === "local" ? " · gate's nginx" : " · agent's nginx") : null),
        h("div", { class: "cell-sub" }, c.image, images.mark(c))),
      h("td", {}, ctrState(c), h("div", { class: "cell-sub" }, c.status)),
      h("td", { class: "num" }, c.cpu != null ? pct(c.cpu) : "–"),
      h("td", { class: "num" }, c.mem ? bytes(c.mem) : "–"),
      h("td", {}, h("div", { class: "chips" }, ports.length ? ports : h("span", { class: "muted" }, "–"))),
      h("td", {}, c.domains?.length ? h("div", { class: "stack" }, c.domains.map(d => d.startsWith("*") ? h("span", {}, d) : h("a", { href: `https://${d}`, target: "_blank", rel: "noopener noreferrer" }, d))) : h("span", { class: "muted" }, "–")),
      h("td", {}, h("div", { class: "actions" },
        running ? null : act("play", "Start", "", () => action(c, "start")),
        running && !c.self ? act("stop", "Stop", "", () => action(c, "stop")) : null,
        act("restart", "Restart", "", () => action(c, "restart")),
        act("logs", "Logs", "", () => showLogs(`/containers/${encodeURIComponent(c.id)}/logs`, c.name)),
        act("info", "Details", "", () => details(c)),
        !running && !c.self && !c.nginx ? act("trash", "Remove", "danger", () => remove(c)) : null)));
  }

  async function action(c, a) {
    if (a !== "start") {
      const warn = c.self ? (current.id === "local" ? "The gate will restart and this page will reconnect in a few seconds." : "The agent will restart: this server is unreachable for a few seconds.")
        : c.domains?.length ? `${c.domains.join(", ")} will be unavailable until it is back.` : null;
      const ok = await confirmDialog({ title: `${a === "stop" ? "Stop" : "Restart"} ${c.name}?`, body: warn, confirm: a === "stop" ? "Stop" : "Restart", danger: a === "stop" });
      if (!ok) return;
    }
    try {
      await node.post(`/containers/${encodeURIComponent(c.id)}/${a}`);
      toast(`${c.name}: ${a === "start" ? "started" : a === "stop" ? "stopped" : "restarted"}`);
    } catch (e) { fail(e); }
    load();
  }

  async function remove(c) {
    if (!await confirmDialog({ title: `Remove ${c.name}?`, body: "The container is deleted. Its volumes and image are kept. If it belongs to a compose project, `docker compose up` recreates it.", confirm: "Remove", danger: true })) return;
    try { await node.del(`/containers/${encodeURIComponent(c.id)}`); toast(`${c.name} removed`); } catch (e) { fail(e); }
    load();
  }

  return poll(load, 15000);
}

export function showLogs(path, name) {
  const log = logView(`Logs for ${name}`);
  const tail = h("select", { "aria-label": "Lines" }, ["200", "1000", "5000"].map(v => h("option", { value: v }, `Last ${v} lines`)));
  const follow = h("input", { type: "checkbox", checked: true });
  const ts = h("input", { type: "checkbox" });
  tail.style.width = "auto";
  const d = drawer(`Logs · ${name}`, h("div", { class: "row" }, tail, check("Follow", follow), check("Timestamps", ts), log.search, log.count), log.err, log.pre);
  const start = () =>
    log.load(nodePath(path) + `?tail=${tail.value}&follow=${follow.checked ? 1 : 0}&timestamps=${ts.checked ? 1 : 0}`, Number(tail.value));
  [tail, follow, ts].forEach(x => x.addEventListener("change", start));
  d.onClose(log.close);
  start();
}

async function details(c) {
  const info = h("div", { class: "muted" }, "Loading…");
  let range = "1h";
  const cpu = createChart({ title: "CPU (share of the whole host)", series: [{ name: "CPU" }], format: pct });
  const mem = createChart({ title: "Memory", series: [{ name: "Memory" }], format: bytes });
  const seg = segmented([["1h", "1 hour"], ["24h", "24 hours"]], range, v => { range = v; loadCharts(); });
  const peaks = containerPeaks(c.name);
  const d = drawer(c.name, h("div", { class: "row" }, ctrState(c), h("span", { class: "muted" }, c.image)), info,
    h("div", { class: "row" }, h("span", { class: "muted small" }, "History"), seg), h("div", { class: "card" }, cpu.el), h("div", { class: "card" }, mem.el), peaks.el);
  async function loadCharts() {
    const m = await node.get(`/metrics/container/${encodeURIComponent(c.name)}?range=${range}`);
    const t = m.points.map(r => r[0]);
    const last = m.points[m.points.length - 1];
    cpu.update(t, [m.points.map(r => r[1])], last ? pct(last[1]) + " now" : "");
    mem.update(t, [m.points.map(r => r[2])], last ? bytes(last[2]) + " now" : "");
  }
  const stop = poll(loadCharts, 30000);
  const stopPeaks = poll(peaks.refresh, 60000);
  d.onClose(() => { stop(); stopPeaks(); cpu.destroy(); mem.destroy(); });
  try {
    const x = await node.get(`/containers/${encodeURIComponent(c.id)}`);
    const kv = (k, v) => h("tr", {}, h("th", {}, k), h("td", {}, v || h("span", { class: "muted" }, "–")));
    info.className = "table-wrap";
    info.replaceChildren(h("table", {}, h("tbody", {},
      kv("Created", new Date(x.created).toLocaleString()),
      kv("Started", x.running ? `${new Date(x.startedAt).toLocaleString()} (${ago(x.startedAt)})` : `Exited ${x.exitCode} at ${new Date(x.finishedAt).toLocaleString()}`),
      kv("Restart policy", `${x.restartPolicy || "no"} · restarted ${x.restartCount} times`),
      kv("Health", x.health),
      kv("Networks", Object.entries(x.networks).map(([n, ip]) => h("div", { class: "mono" }, `${n}  ${ip}`))),
      kv("Exposed ports", x.exposed?.length ? h("div", { class: "chips" }, x.exposed.map(p => h("span", { class: "chip" }, p))) : null),
      kv("Mounts", x.mounts.length ? x.mounts.map(m => h("div", { class: "mono small" }, `${m.Source || m.Type} → ${m.Destination}${m.RW ? "" : " (ro)"}`)) : null),
      kv("ID", h("span", { class: "mono small" }, x.id)))));
  } catch (e) { info.textContent = e.message; }
}

// ---- Domains ---------------------------------------------------------------------

function certBadge(d) {
  if (!d.https) return badge("idle", "HTTP only");
  const c = d.cert || {};
  if (c.state === "pending") return badge("warning", "Issuing…");
  const left = daysLeft(c.notAfter);
  if (c.state === "error" && (left == null || left < 0)) return badge("critical", "Certificate failed");
  if (left != null && left >= 0) {
    if (c.state === "error") return badge("serious", `Renewal failed · ${left} days left`);
    return badge(left < 14 ? "warning" : "good", `HTTPS · ${left} days left`);
  }
  return badge("idle", "No certificate yet");
}

function targetText(d) {
  if (d.targetKind === "container") return `${d.targetHost}:${d.targetPort}`;
  if (d.targetKind === "host") return `host port ${d.targetPort}`;
  return `${d.targetHost}:${d.targetPort}`;
}

function siteTargetText(t) {
  if (t.kind === "files") return `files in ${t.to}`;
  if (t.kind === "redirect") return `redirects to ${t.to.replace(/\$\{?request_uri\}?$/, "")}`;
  return t.via?.length ? t.via.join(", ") : t.to.replace(/^http:\/\//, "");
}

// Link to a server's own Domains page, for lists that span servers.
function serverCell(s) {
  return h("td", {}, h("a", { href: `#/${encodeURIComponent(s.id)}/domains` }, s.name));
}

// The websites nginx already serves from configs the gate does not own. On the page of
// all servers each site carries its server.
function sitesCard(sites, all = false) {
  const name = (s, n) => /^[a-z0-9.-]+$/.test(n) && !n.startsWith(".")
    ? h("a", { href: `${s.https ? "https" : "http"}://${n}`, target: "_blank", rel: "noopener noreferrer" }, n) : n;
  return h("div", { class: "card table-wrap" },
    h("div", { class: "card-head" }, h("h2", {}, all ? "Other sites on your servers' nginx" : "Other sites on this server's nginx"), h("span", { class: "sub" }, "view only")),
    h("p", { class: "muted small" }, "These were set up outside the gate, which never changes them. To change one, edit its file on the server."),
    h("table", {},
      h("thead", {}, h("tr", {}, h("th", {}, "Domain"), all ? h("th", {}, "Server") : null, h("th", {}, "Goes to"), h("th", {}, "Status"), h("th", {}, "Config file"))),
      h("tbody", {}, sites.map(s => h("tr", {},
        h("td", {}, h("div", { class: "cell-main" }, name(s, s.names[0])),
          s.names.length > 1 ? h("div", { class: "cell-sub" }, s.names.slice(1).join(", ")) : null),
        all ? serverCell(s.server) : null,
        h("td", {}, s.targets.length ? s.targets.map(t => h("div", {}, h("span", { class: "mono" }, siteTargetText(t)),
          t.path !== "/" ? h("span", { class: "muted small" }, ` for ${t.path}`) : null)) : h("span", { class: "muted" }, "–")),
        h("td", {}, s.https ? badge("good", "HTTPS") : badge("idle", "HTTP only")),
        h("td", {}, h("span", { class: "mono small" }, s.file)))))));
}

const byName = (a, b) => a.names[0].localeCompare(b.names[0]);

function domainsTable(rows, all = false) {
  return h("div", { class: "card table-wrap" }, h("table", {},
    h("thead", {}, h("tr", {}, h("th", {}, "Domain"), all ? h("th", {}, "Server") : null, h("th", {}, "Goes to"), h("th", {}, "Status"), h("th", {}, h("span", { hidden: true }, "Actions")))),
    h("tbody", {}, rows)));
}

// One domain with its actions. on is the API of the server that has it (see nodeOf);
// server is given only where the list spans servers.
function domainRow(d, on, reload, server) {
  const name = d.names[0], where = server ? ` on ${server.name}` : "";
  const act = (text, fn, cls) => h("button", { class: "ghost sm " + (cls || ""), type: "button", "aria-label": `${text} for ${name}${where}`, onclick: e => busy(e.currentTarget, fn) }, text);

  async function probe() {
    try {
      const res = await on.post(`/domains/${d.id}/probe`);
      const bad = res.filter(r => !r.ok);
      if (!bad.length && d.dns) toast(`The Cloudflare token can prove ${res.map(r => r.name).join(", ")}`);
      else if (!bad.length) toast(`${res.map(r => r.name).join(", ")} reach ${server ? server.name : "this server"}`);
      else bad.forEach(r => toast(r.error, "error"));
    } catch (e) { fail(e); }
  }
  async function issue() {
    try { await on.post(`/domains/${d.id}/cert`, {}); toast(`Requesting a certificate for ${name}…`); } catch (e) { fail(e); }
    reload();
  }
  async function del() {
    if (!await confirmDialog({ title: `Delete ${name}${where}?`, body: "nginx stops serving these names and the certificate is deleted. The container is not touched.", confirm: "Delete domain", danger: true })) return;
    try { await on.del(`/domains/${d.id}`); toast(`${name} deleted`); } catch (e) { fail(e); }
    reload();
  }

  return h("tr", {},
    h("td", {}, h("div", { class: "cell-main" }, d.enabled && !name.startsWith("*") // a wildcard is no address to open
      ? h("a", { href: `${d.https && d.cert?.state === "valid" ? "https" : "http"}://${name}`, target: "_blank", rel: "noopener noreferrer" }, name)
      : name),
      d.names.length > 1 ? h("div", { class: "cell-sub" }, d.names.slice(1).join(", ")) : null),
    server ? serverCell(server) : null,
    h("td", {}, h("span", { class: "mono" }, targetText(d)), h("div", { class: "cell-sub" },
      [d.targetTLS && "upstream HTTPS", d.websockets && "WebSockets", d.allowIPs?.length && `${d.allowIPs.length} allowed IPs`, d.maxBodyMB && `${d.maxBodyMB} MB uploads`, d.rateLimit && `${d.rateLimit} req/s per visitor`].filter(Boolean).join(" · "))),
    h("td", {}, d.enabled ? certBadge(d) : badge("idle", "Disabled"),
      d.cert?.error ? h("div", { class: "error-text" }, d.cert.error) : null),
    h("td", {}, h("div", { class: "actions" },
      act("Edit", () => editDomain(d, reload, on, where)),
      act("Check DNS", probe),
      d.https && d.enabled ? act(d.cert?.state === "valid" ? "Renew" : "Get certificate", issue) : null,
      act("Delete", del, "danger"))));
}

export function domains(root) {
  let data = { domains: [] };
  const others = h("div", {});
  const body = h("div", {});
  const banner = h("div", {});
  root.append(h("div", { class: "page" },
    pageHead("Domains", "Connect a domain to a container or internal port", h("button", { class: "primary", type: "button", onclick: () => editDomain(null, load) }, icon("plus"), "Add domain")),
    banner, body, others));

  async function loadSites() {
    try {
      const { sites } = await node.get("/nginx/sites");
      others.replaceChildren(sites.length ? sitesCard(sites) : "");
    } catch (e) {
      if (!(e instanceof ApiError) || e.status === 401) throw e;
      // 404 is an agent from before this list. Without nginx there is nothing to list.
      others.replaceChildren(e.status === 404 ? "" : h("p", { class: "muted small" }, `Could not read the other sites on this server's nginx: ${e.message}`));
    }
  }

  async function load() {
    data = await node.get("/domains");
    banner.replaceChildren(data.acmeStaging ? h("div", { class: "callout warning" }, h("p", {}, "Certificates come from Let's Encrypt staging. Browsers will not trust them. Remove GATE_ACME_DIRECTORY to use production.")) : "");
    render();
    return data.domains.some(d => d.cert?.state === "pending");
  }

  function render() {
    if (!data.domains.length) {
      body.replaceChildren(h("div", { class: "card" }, empty("No domains yet",
        "Point a domain's DNS A record at this server, then add it here and choose the container or port it should reach. The gate writes the nginx config and gets the certificate.",
        h("button", { class: "primary", type: "button", onclick: () => editDomain(null, load) }, icon("plus"), "Add domain"))));
      return;
    }
    const on = nodeOf(current.id);
    body.replaceChildren(domainsTable(data.domains.slice().sort(byName).map(d => domainRow(d, on, refresh))));
  }

  // Poll fast while a certificate is being issued, slowly otherwise.
  let timer = null, stopped = false;
  async function refresh() {
    clearTimeout(timer);
    let pending = false;
    try { pending = await load(); } catch (e) { if (!(e instanceof ApiError)) console.warn(e); }
    if (!stopped) timer = setTimeout(refresh, pending ? 3000 : 20000);
  }
  refresh();
  const stopSites = poll(loadSites, 60000);
  return () => { stopped = true; clearTimeout(timer); stopSites(); };
}

// ---- All domains: every server's, in one list ---------------------------------------

export function allDomains(root) {
  let list = [], loaded = false, q = "", only = "";
  const got = {}; // per server id: { domains, staging, error, sites, sitesError, sitesAt }
  const search = h("input", { type: "search", placeholder: "Filter by domain, target or server", "aria-label": "Filter domains", oninput: e => { q = e.target.value.trim().toLowerCase(); render(); } });
  search.style.width = "260px";
  const pick = h("select", { "aria-label": "Server", hidden: true, onchange: e => { only = e.target.value; render(); } });
  pick.style.width = "auto";
  const count = h("span", { class: "sub" });
  const notes = h("div", { class: "stack" }), body = h("div", {}), others = h("div", {});
  root.append(h("div", { class: "page" },
    h("div", { class: "page-head" }, h("h1", {}, "All domains"), count, h("span", { class: "spacer" }), search, pick),
    notes, body, others));
  body.append(h("p", { class: "muted" }, "Loading domains…"));

  // Rebuilt only when the servers change, so a poll does not close an open dropdown.
  let pickKey = "";
  function renderPick() {
    const key = JSON.stringify(list.map(s => [s.id, s.name]));
    if (key === pickKey) return;
    pickKey = key;
    if (!list.some(s => s.id === only)) only = "";
    pick.replaceChildren(h("option", { value: "" }, "All servers"), ...list.map(s => h("option", { value: s.id }, s.name)));
    pick.value = only;
    pick.hidden = list.length < 2;
  }

  function render() {
    renderPick();
    const servers = list.filter(s => !only || s.id === only);
    const match = (s, names, target) => !q || [...names, target, s.name].some(t => t.toLowerCase().includes(q));
    const all = servers.flatMap(s => (got[s.id]?.domains || []).map(d => ({ d, s })));
    const shown = all.filter(({ d, s }) => match(s, d.names, targetText(d))).sort((a, b) => byName(a.d, b.d));
    const waiting = servers.some(s => !got[s.id]?.domains && !got[s.id]?.error);
    const read = servers.filter(s => got[s.id]?.domains).length;
    count.textContent = loaded ? (shown.length === all.length ? `${all.length} on ${read} server${read === 1 ? "" : "s"}` : `${shown.length} of ${all.length}`) : "";

    const failed = servers.filter(s => got[s.id]?.error), staging = servers.filter(s => got[s.id]?.staging);
    notes.replaceChildren(...[
      failed.length ? h("div", { class: "callout warning" }, h("p", {}, "The domains of these servers are not listed:"),
        failed.map(s => h("p", { class: "small" }, `${s.name}: ${got[s.id].error}`))) : null,
      staging.length ? h("div", { class: "callout warning" }, h("p", {}, `Certificates on ${staging.map(s => s.name).join(", ")} come from Let's Encrypt staging. Browsers will not trust them.`)) : null,
    ].filter(Boolean));
    notes.hidden = !notes.childNodes.length;

    if (shown.length) body.replaceChildren(domainsTable(shown.map(({ d, s }) => domainRow(d, nodeOf(s.id), refresh, s)), true));
    else if (all.length) body.replaceChildren(h("div", { class: "card" }, empty("No domains match", "Change the filter.")));
    else if (waiting) body.replaceChildren(h("p", { class: "muted" }, "Loading domains…"));
    else if (failed.length) body.replaceChildren();
    else body.replaceChildren(h("div", { class: "card" }, empty("No domains yet", "Open a server's Domains page to add one.",
      h("a", { class: "btn", href: `#/${encodeURIComponent(only || "local")}/domains` }, "Open Domains"))));

    const sites = servers.flatMap(s => (got[s.id]?.sites || []).map(x => ({ ...x, server: s })))
      .filter(x => match(x.server, x.names, x.targets.map(siteTargetText).join(" "))).sort(byName);
    const unread = servers.filter(s => got[s.id]?.sitesError);
    others.replaceChildren(...[
      sites.length ? sitesCard(sites, true) : null,
      ...unread.map(s => h("p", { class: "muted small" }, `Could not read the other sites on ${s.name}'s nginx: ${got[s.id].sitesError}`)),
    ].filter(Boolean));
  }

  let timer = null, stopped = false, run = 0;

  async function loadServer(s, mine) {
    const x = got[s.id] ||= {};
    if (!s.local && !s.status.online) {
      got[s.id] = { error: s.status.paired ? "offline" : "its agent is not linked yet" };
      return;
    }
    const on = nodeOf(s.id);
    try {
      const r = await on.get("/domains");
      if (mine !== run) return;
      x.domains = r.domains; x.staging = r.acmeStaging; x.error = "";
    } catch (e) {
      if (mine !== run) return;
      got[s.id] = { error: e.message };
      return;
    }
    // Reading these makes nginx print its whole config, so do it once a minute.
    if (x.sitesAt && Date.now() - x.sitesAt < 60000) return;
    x.sitesAt = Date.now();
    on.get("/nginx/sites").then(r => { x.sites = r.sites; x.sitesError = ""; },
      e => { x.sites = []; x.sitesError = e.status === 404 ? "" : e.message; }) // 404: an agent from before this list
      .then(() => { if (!stopped) render(); });
  }

  // Each server shows as soon as it answers. A newer refresh takes over from an older one.
  async function refresh() {
    clearTimeout(timer);
    if (stopped) return;
    const mine = ++run;
    try {
      const r = await api.get("/api/servers");
      if (stopped || mine !== run) return;
      list = r.servers; loaded = true;
      await Promise.all(list.map(s => loadServer(s, mine).then(() => { if (!stopped && mine === run) render(); })));
    } catch (e) {
      if (!stopped && !loaded) body.replaceChildren(h("p", { class: "error-text" }, e.message));
      if (!(e instanceof ApiError)) console.warn(e);
    }
    if (stopped || mine !== run) return;
    const pending = list.some(s => got[s.id]?.domains?.some(d => d.cert?.state === "pending"));
    const next = () => { if (document.hidden) timer = setTimeout(next, 3000); else refresh(); };
    timer = setTimeout(next, pending ? 3000 : 20000);
  }
  refresh();
  return () => { stopped = true; clearTimeout(timer); };
}

// on is the API of the server the domain is on; where names it in the title.
async function editDomain(d, done, on = nodeOf(current.id), where = "") {
  const isNew = !d;
  d = d || { names: [], targetKind: "container", targetHost: "", targetPort: 80, https: true, forceHTTPS: true, websockets: true, maxBodyMB: 50, rateLimit: 0, allowIPs: [], extra: "", enabled: true };
  let kind = d.targetKind;
  const names = h("textarea", { rows: "2", placeholder: "example.com\nwww.example.com", spellcheck: "false" }, d.names.join("\n"));
  const conflictBox = h("div", {});
  const ctrSel = h("select", {}, h("option", { value: "" }, "Loading containers…"));
  const portIn = h("input", { type: "number", min: "1", max: "65535", value: String(d.targetPort), list: "gate-ports" });
  const ports = h("datalist", { id: "gate-ports" });
  const hostIn = h("input", { type: "text", placeholder: "10.0.0.5 or internal-host", value: d.targetKind === "address" ? d.targetHost : "", spellcheck: "false" });
  const tls = h("input", { type: "checkbox", checked: d.targetTLS });
  const https = h("input", { type: "checkbox", checked: d.https });
  const force = h("input", { type: "checkbox", checked: d.forceHTTPS });
  const ws = h("input", { type: "checkbox", checked: d.websockets });
  const enabled = h("input", { type: "checkbox", checked: d.enabled });
  const dns = dnsProof(on, !!d.dns, () => names.value.split(/[\s,]+/).filter(Boolean));
  const body = h("input", { type: "number", min: "0", max: "10240", value: String(d.maxBodyMB || 0) });
  const rate = h("input", { type: "number", min: "0", max: "10000", value: String(d.rateLimit || 0) });
  const allow = h("textarea", { rows: "2", placeholder: "203.0.113.7\n198.51.100.0/24", spellcheck: "false" }, (d.allowIPs || []).join("\n"));
  const extra = h("textarea", { rows: "3", placeholder: "proxy_read_timeout 300s;", spellcheck: "false" }, d.extra || "");
  const err = h("div", { class: "error-text", role: "alert" });
  const out = h("pre", { class: "out", hidden: true });
  const save = h("button", { class: "primary", type: "submit" }, isNew ? "Add domain" : "Save changes");

  const ctrRow = h("div", { class: "form-row" }, field("Container", ctrSel), field("Port", portIn));
  const hostRow = h("div", { class: "form-row" }, field("Host or IP", hostIn), field("Port", h("input", { type: "number" })));
  const hostPort = h("div", { class: "form-row" }, h("div", { class: "muted small" }, "An app running directly on the server, outside Docker. It must listen on 0.0.0.0 (or the Docker gateway address), not 127.0.0.1."), field("Port", h("input", { type: "number" })));
  // One port input, moved between rows so its value is kept when switching kind.
  const place = () => {
    const rowFor = { container: ctrRow, address: hostRow, host: hostPort }[kind];
    [ctrRow, hostRow, hostPort].forEach(r => { r.hidden = r !== rowFor; });
    rowFor.lastChild.replaceChildren(rowFor.lastChild.firstChild, portIn);
  };
  const kindSeg = segmented([["container", "Container"], ["host", "Host port"], ["address", "Address"]], kind, v => { kind = v; place(); });
  place();
  https.addEventListener("change", () => { force.disabled = !https.checked; });
  force.disabled = !https.checked;

  let targets = [];
  on.get("/targets").then(list => {
    targets = list;
    ctrSel.replaceChildren(h("option", { value: "" }, "Choose a container"),
      ...list.map(t => h("option", { value: t.name }, `${t.name}${t.state !== "running" ? ` (${t.state})` : ""}${t.ports.length ? " · " + t.ports.join(", ") : ""}`)));
    if (d.targetKind === "container") ctrSel.value = d.targetHost;
    syncPorts(false);
  }).catch(e => { ctrSel.replaceChildren(h("option", { value: "" }, e.message)); });
  function syncPorts(pick) {
    const t = targets.find(x => x.name === ctrSel.value);
    ports.replaceChildren(...(t?.ports || []).map(p => h("option", { value: String(p) })));
    if (pick && t?.ports.length) portIn.value = String(t.ports[0]);
  }
  ctrSel.addEventListener("change", () => syncPorts(true));

  let ct = null;
  const checkConflicts = () => {
    clearTimeout(ct);
    ct = setTimeout(async () => {
      const list = names.value.split(/[\s,]+/).filter(Boolean);
      if (!list.length) return conflictBox.replaceChildren();
      try {
        const r = await on.post("/domains/conflicts", { names: list });
        conflictBox.replaceChildren(r.conflicts.length ? h("div", { class: "callout warning" },
          h("p", {}, "Another nginx config already serves these names. nginx will use whichever it loads first, so remove the old one or expect warnings:"),
          r.conflicts.map(c => h("p", { class: "mono small" }, c))) : "");
      } catch { conflictBox.replaceChildren(); }
    }, 500);
  };
  names.addEventListener("input", checkConflicts);
  if (!isNew) checkConflicts();

  const form = h("form", { class: "form" },
    field("Domain names", names, "one per line; the first is the main one"), conflictBox,
    h("fieldset", {}, h("legend", {}, "Goes to"), kindSeg, ctrRow, hostRow, hostPort, ports,
      check("The app itself serves HTTPS", tls, "Rare. Leave off for normal apps that speak plain HTTP inside the server.")),
    h("fieldset", {}, h("legend", {}, "HTTPS"),
      check("Get a free Let's Encrypt certificate", https, "Issued automatically once DNS points here, and renewed before it expires."),
      check("Send HTTP visitors to HTTPS", force),
      dns.el),
    h("fieldset", {}, h("legend", {}, "Options"),
      check("Allow WebSockets", ws, "Needed for live updates in many apps. Harmless when unused."),
      field("Upload size limit (MB)", body, "0 keeps nginx's default"),
      field("Requests per second per visitor", rate, "0 for no limit; short bursts are allowed, the rest get error 429"),
      field("Only allow these IPs", allow, "leave empty to allow everyone"),
      h("details", {}, h("summary", {}, "Extra nginx directives"),
        h("div", { class: "stack" }, h("p", { class: "muted small" }, "Added inside the domain's location block. nginx checks them before anything goes live."), extra)),
      check("Enabled", enabled, "Turn off to stop serving the domain without deleting it.")),
    err, out, h("div", { class: "form-actions" }, h("button", { type: "button", onclick: () => dr.close() }, "Cancel"), save));
  const dr = drawer(isNew ? "Add domain" : `Edit ${d.names[0]}${where}`, form);

  form.addEventListener("submit", async e => {
    e.preventDefault();
    err.textContent = ""; out.hidden = true;
    const payload = {
      names: names.value.split(/[\s,]+/).filter(Boolean),
      targetKind: kind,
      targetHost: kind === "container" ? ctrSel.value : kind === "address" ? hostIn.value.trim() : "",
      targetPort: Number(portIn.value), targetTLS: tls.checked,
      https: https.checked, forceHTTPS: force.checked, websockets: ws.checked,
      maxBodyMB: Number(body.value) || 0,
      rateLimit: Number(rate.value) || 0,
      allowIPs: allow.value.split(/[\s,]+/).filter(Boolean),
      extra: extra.value, enabled: enabled.checked, dns: dns.checked(),
    };
    await busy(save, async () => {
      try {
        if (!await dns.saved()) return;
        if (isNew) await on.post("/domains", payload);
        else await on.put(`/domains/${d.id}`, payload);
        toast(payload.https && payload.enabled ? `${payload.names[0]} is live. Requesting its certificate…` : `${payload.names[0]} saved`);
        dr.close();
        done();
      } catch (ex) {
        err.textContent = ex.message;
        if (ex.body?.output) { out.textContent = ex.body.output; out.hidden = false; }
      }
    });
  });
}

// ---- Nginx -----------------------------------------------------------------------------

export function nginx(root) {
  const status = h("div", { class: "muted" }, "Loading…");
  const output = h("pre", { class: "out", hidden: true });
  const cfgPre = h("pre", { class: "out" });
  const cfgSearch = h("input", { type: "search", placeholder: "Filter lines", "aria-label": "Filter config lines" });
  cfgSearch.style.width = "220px";
  let cfgText = "";
  const renderCfg = () => {
    const q = cfgSearch.value.toLowerCase();
    if (!q) { cfgPre.textContent = cfgText; return; }
    let file = "";
    const lines = [];
    for (const l of cfgText.split("\n")) {
      if (l.startsWith("# configuration file ")) { file = l; continue; }
      if (l.toLowerCase().includes(q)) { if (file) { lines.push(file); file = ""; } lines.push(l); }
    }
    cfgPre.textContent = lines.join("\n") || "No matching lines.";
  };
  cfgSearch.addEventListener("input", renderCfg);

  const testBtn = h("button", { type: "button", onclick: e => busy(e.currentTarget, async () => {
    try {
      const r = await node.post("/nginx/test");
      output.hidden = false; output.textContent = r.output;
      toast(r.ok ? "Configuration is valid" : "nginx found problems", r.ok ? "ok" : "error");
    } catch (ex) { fail(ex); }
  }) }, "Test config");
  const reloadBtn = h("button", { class: "primary", type: "button", onclick: e => busy(e.currentTarget, async () => {
    try { await node.post("/nginx/reload"); toast("Gate vhosts rewritten and nginx reloaded"); load(); } catch (ex) { fail(ex); if (ex.body?.output) { output.hidden = false; output.textContent = ex.body.output; } }
  }) }, "Re-apply and reload");
  const loadCfg = h("button", { type: "button", onclick: e => busy(e.currentTarget, async () => {
    try { cfgText = await node.text("/nginx/config"); renderCfg(); } catch (ex) { fail(ex); }
  }) }, "Load full config");

  root.append(h("div", { class: "page" },
    pageHead("Nginx", null, testBtn, reloadBtn),
    h("div", { class: "card" }, status, output),
    h("div", { class: "card" }, h("div", { class: "card-head" }, h("h2", {}, "Effective configuration"), h("span", { class: "sub" }, "nginx -T"), h("span", { class: "spacer" }), cfgSearch, loadCfg), cfgPre),
    h("div", { class: "card" }, h("div", { class: "card-head" }, h("h2", {}, "Logs"), h("span", { class: "spacer" }),
      h("button", { type: "button", onclick: () => showLogs("/nginx/logs", "nginx") }, icon("logs"), "Open nginx logs")),
      h("p", { class: "muted" }, "Access and error logs as nginx writes them to the container's output."))));
  cfgPre.textContent = "Load the configuration to see every file nginx uses, including your own vhosts.";

  async function load() {
    const s = await node.get("/nginx/status");
    const kv = (k, v) => h("tr", {}, h("th", {}, k), h("td", {}, v));
    status.className = "stack";
    status.replaceChildren(...[
      h("div", { class: "row" }, s.running ? badge("good", "Running") : badge("critical", s.state || "Not found"), h("span", { class: "cell-main" }, s.container), s.version ? h("span", { class: "muted" }, s.version) : null),
      s.error ? h("div", { class: "callout critical" }, h("p", {}, s.error)) : null,
      s.confError && s.confState !== "current" ? h("div", { class: "callout warning" }, h("p", {}, "nginx.conf could not be updated. nginx keeps running with the previous one. Press Re-apply and reload to try again."), h("p", { class: "small" }, s.confError)) : null,
      s.running && !s.included ? nginxSetupSteps(s, e => busy(e.currentTarget, () => load().catch(fail))) : null,
      h("div", { class: "table-wrap" }, h("table", {}, h("tbody", {},
        kv("Image", s.image || "–"),
        kv("Started", s.startedAt ? `${new Date(s.startedAt).toLocaleString()} (${ago(s.startedAt)})` : "–"),
        kv("Gate vhost folder", h("span", { class: "mono" }, s.vhostDir)),
        kv("nginx reaches the gate at", h("span", { class: "mono" }, s.gateUpstream || "not linked yet")),
        s.confState ? kv("nginx.conf", { current: "Up to date", outdated: "From an earlier version",
          edited: "Edited on the server, so updates leave it as it is" }[s.confState] || s.confState) : null,
        kv("Gate vhosts loaded", s.included ? "Yes" : "No"))))].filter(Boolean));
  }
  load().catch(fail);
}

function copyButton(getText, label = "Copy") {
  const b = h("button", { class: "sm", type: "button" }, icon("copy"), label);
  b.addEventListener("click", async () => {
    try { await navigator.clipboard.writeText(getText()); toast("Copied"); }
    catch { toast("Your browser blocked copying: select the text and copy it by hand", "error"); }
  });
  return b;
}

// codeBlock is a snippet with its own copy button.
function codeBlock(text) {
  return h("div", { class: "code-block" }, h("pre", { class: "out" }, text), copyButton(() => text));
}

// nginxSetupSteps walks through making an nginx the gate doesn't own load the gate's
// folder, filled in with this server's own folders and container names.
function nginxSetupSteps(s, recheck) {
  const vhosts = s.hostVhostDir || "<the gate's folder>/state/vhosts";
  const certs = s.hostCertDir || "<the gate's folder>/state/certs";
  const gate = s.gate || "<the gate's container>";
  const compose = s.composeDir && s.composeService;
  const include = `include ${s.nginxVhostDir}/*.conf;`;
  const step = (title, ...body) => h("li", {}, h("strong", {}, title), ...body);

  return h("div", { class: "callout warning nginx-setup" },
    h("h3", {}, "nginx is not loading the gate's vhosts"),
    h("p", {}, `The gate drives the nginx container "${s.container}", but that nginx doesn't read the gate's folder yet. Domains you add here won't work, and certificates can't be issued, until you do these steps once on this server.`),
    h("ol", { class: "steps" },
      step("Mount the gate's folders into nginx, read-only.",
        h("p", {}, compose
          ? ["Add these lines under ", h("code", {}, "volumes:"), ` of the "${s.composeService}" service in `, h("code", {}, `${s.composeDir}/docker-compose.yml`), ":"]
          : `Add these two mounts to the "${s.container}" container:`),
        codeBlock(compose
          ? `      - ${vhosts}:${s.nginxVhostDir}:ro\n      - ${certs}:${s.nginxCertDir}:ro`
          : `-v ${vhosts}:${s.nginxVhostDir}:ro \\\n-v ${certs}:${s.nginxCertDir}:ro`),
        h("p", { class: "muted small" }, "Keep the right-hand paths exactly as they are: the gate's vhosts refer to them.")),
      step("Include the gate's folder in nginx.conf.",
        h("p", {}, s.hostConfFile
          ? ["Open ", h("code", {}, s.hostConfFile), " on this server and add this line inside the ", h("code", {}, "http { }"), " block, next to your other includes:"]
          : ["Add this line inside the ", h("code", {}, "http { }"), ` block of the nginx.conf that "${s.container}" uses (`, h("code", {}, "/etc/nginx/nginx.conf"), " inside the container):"]),
        codeBlock(include)),
      step("Recreate nginx and test it.",
        h("p", {}, "New mounts only take effect when the container is recreated, so a reload isn't enough. Run on this server:"),
        codeBlock(compose
          ? `cd ${s.composeDir} && sudo docker compose up -d --force-recreate ${s.composeService}\nsudo docker exec ${s.container} nginx -t`
          : `# remove "${s.container}" and start it again with the same options plus the two -v lines above, then:\nsudo docker exec ${s.container} nginx -t`)),
      step("Check it here.",
        h("p", {}, "Within about 15 seconds the gate notices the new nginx container, reconnects it to the gate and to your app containers, and writes its vhosts. Then press Check again: this warning goes away and \"Gate vhosts loaded\" says Yes."),
        h("div", { class: "row" }, h("button", { type: "button", onclick: recheck }, "Check again")),
        h("p", { class: "muted small" }, "Still here? Press Test at the top of the page and read nginx's error. The usual causes are a mistyped path or an include outside http { }."),
        h("p", { class: "muted small" }, ["Is \"", s.container, "\" the wrong container? Set ", h("code", {}, "GATE_NGINX_CONTAINER"), ` in the gate's .env, then run `, h("code", {}, "sudo docker compose up -d"), ` in the gate's folder (container "${gate}").`]))));
}

// ---- Alerts -----------------------------------------------------------------------------

export function alerts(root, app) {
  const firingBox = h("div", {});
  const eventsBox = h("div", {});
  const eventsSub = h("span", { class: "sub" });
  firingBox.style.overflowWrap = eventsBox.style.overflowWrap = "anywhere"; // the name of a swarm task is wider than a phone
  let events = [], shown = 50;
  const moreBtn = h("button", { type: "button", hidden: true, onclick: () => { shown += 50; showEvents(); } });
  const formBox = h("div", {});
  // The bot is the core's: it answers for every server.
  const bot = current.id === "local" ? telegramBotCard() : null;
  root.append(h("div", { class: "page" }, pageHead("Alerts", null), firingBox,
    h("div", { class: "grid grid-2" }, h("div", { class: "stack" }, h("div", { class: "card" }, formBox), bot?.el), h("div", { class: "card" }, h("div", { class: "card-head" }, h("h2", {}, "Recent events"), eventsSub), h("div", { class: "stack" }, eventsBox, h("div", { class: "row" }, moreBtn))))));

  // The newest events first. The core's list has those of its agents too, with the server's name.
  function showEvents() {
    eventsBox.replaceChildren(events.length
      ? h("div", { class: "stack" }, events.slice(0, shown).map(e => h("div", {}, h("div", { class: "row" }, e.state === "firing" ? badge("critical", "Fired") : badge("good", "Resolved"), e.server ? h("strong", { class: "small" }, e.server) : null, h("span", { class: "muted small" }, new Date(e.t).toLocaleString())), h("div", { class: "small" }, e.message))))
      : empty("No events yet", "Alerts that fire or resolve show up here."));
    moreBtn.hidden = events.length <= shown;
    moreBtn.textContent = `Show more (${events.length - shown} older)`;
  }

  let built = false;
  async function load() {
    const a = await node.get("/alerts");
    app.setAlertCount(a.firing.length);
    firingBox.replaceChildren(a.firing.length
      ? h("div", { class: "card" }, h("div", { class: "card-head" }, h("h2", {}, "Active now")),
        h("div", { class: "stack" }, a.firing.map(f => h("div", { class: "row" }, badge("critical", "Firing"), h("span", {}, f.message), h("span", { class: "muted" }, `since ${ago(f.since)}`)))))
      : h("div", { class: "callout" }, h("p", {}, "Nothing is wrong right now.")));
    bot?.load();
    events = a.events;
    // An agent from before the history was saved does not send eventsKept.
    eventsSub.textContent = a.eventsKept ? `${current.id === "local" ? "from all servers, " : ""}the last ${a.eventsKept} are kept, also after a restart` : "kept until the agent restarts";
    showEvents();
    if (!built) { built = true; current.id === "local" ? buildForm(a.settings) : showManaged(a.settings); }
  }

  // An agent finds its problems with the core's thresholds; the core sends the alerts.
  function showManaged(s) {
    const lim = (v, unit = "%") => v > 0 ? `${v}${unit}` : "Off";
    formBox.replaceChildren(h("div", { class: "form" },
      h("div", { class: "card-head" }, h("h2", {}, "When to alert")),
      h("p", {}, "The core watches this server and sends its alerts through the core's webhook, Telegram, ntfy or email. It also tells you when this server stops answering."),
      h("div", { class: "stack small" },
        h("div", {}, `CPU above ${lim(s.cpuPct)}, memory above ${lim(s.memPct)}, disk above ${lim(s.diskPct)}, for ${s.forMinutes} min`),
        h("div", {}, `Container memory that keeps growing: ${s.memGrowth ? "on" : "off. If it is on in the core, update this agent."}`),
        h("div", {}, `Containers: ${s.containerDown ? "on" : "off"} · Certificates: ${s.certDays > 0 ? `within ${s.certDays} days` : "off"}`)),
      h("div", { class: "form-actions" }, h("a", { class: "btn", href: "#/local/alerts" }, "Change on the core"))));
  }

  function buildForm(s) {
    const num = (v, min, max) => h("input", { type: "number", min: String(min), max: String(max), value: String(v) });
    const f = {
      cpuPct: num(s.cpuPct, 0, 100), memPct: num(s.memPct, 0, 100), diskPct: num(s.diskPct, 0, 100),
      forMinutes: num(s.forMinutes, 1, 60), certDays: num(s.certDays, 0, 60), cooldownMin: num(s.cooldownMin, 0, 1440),
      containerDown: h("input", { type: "checkbox", checked: s.containerDown }),
      memGrowth: h("input", { type: "checkbox", checked: s.memGrowth }),
      webhookURL: h("input", { type: "url", value: s.webhookURL, placeholder: "https://hooks.slack.com/… or a Discord webhook" }),
      smtpHost: h("input", { type: "text", value: s.smtpHost, placeholder: "smtp.example.com" }),
      smtpPort: num(s.smtpPort || 587, 1, 65535),
      smtpUser: h("input", { type: "text", value: s.smtpUser, autocomplete: "off" }),
      smtpPass: h("input", { type: "password", placeholder: s.smtpHasPass ? "Saved. Type to replace" : "", autocomplete: "new-password" }),
      smtpFrom: h("input", { type: "text", value: s.smtpFrom, placeholder: "alerts@example.com" }),
      smtpTo: h("input", { type: "text", value: s.smtpTo, placeholder: "you@example.com, team@example.com" }),
      telegramToken: h("input", { type: "password", autocomplete: "new-password" }),
      telegramChat: h("input", { type: "text", value: s.telegramChat || "", placeholder: "123456789, -100… or @channel", autocomplete: "off" }),
      ntfyURL: h("input", { type: "url", value: s.ntfyURL || "", placeholder: "https://ntfy.sh/your-topic" }),
      ntfyToken: h("input", { type: "password", autocomplete: "new-password" }),
      ntfyForget: h("input", { type: "checkbox" }),
    };
    // A saved token never comes back to the browser: its field only says there is one.
    const forget = check("Forget the saved token", f.ntfyForget, "For a topic that needs no token, or a new server without one.");
    const showTokens = r => {
      f.telegramToken.value = f.ntfyToken.value = "";
      f.telegramToken.placeholder = r.telegramHasToken ? "Saved. Type to replace" : "123456789:ABC…";
      f.ntfyToken.placeholder = r.ntfyHasToken ? "Saved. Type to replace" : "tk_…";
      f.ntfyForget.checked = false;
      forget.hidden = !r.ntfyHasToken;
    };
    showTokens(s);
    const err = h("div", { class: "error-text", role: "alert" });
    // The form is long: Enter in a field at its top can leave the message out of view.
    const problem = ex => { err.textContent = ex.message; err.scrollIntoView({ block: "nearest" }); };
    const save = h("button", { class: "primary", type: "submit" }, "Save alert settings");
    const test = h("button", { type: "button", onclick: e => busy(e.currentTarget, async () => {
      err.textContent = "";
      try { const r = await node.post("/alerts/test"); toast(`Test alert sent: ${r.channels.join(", ")}`); } catch (ex) { problem(ex); }
    }) }, "Send test alert");
    const form = h("form", { class: "form" },
      h("div", { class: "card-head" }, h("h2", {}, "When to alert")),
      h("p", { class: "muted small" }, "These apply to every server. The core sends the alerts for all of them, and tells you when one stops answering."),
      h("div", { class: "grid grid-4" }, field("CPU above (%)", f.cpuPct), field("Memory above (%)", f.memPct), field("Disk above (%)", f.diskPct), field("For (minutes)", f.forMinutes)),
      check("A container crashes, restart-loops or turns unhealthy, or a PM2 app keeps crashing", f.containerDown, "Restarting 5 times in 10 minutes counts as a loop. Containers you stop from the gate don't count."),
      h("div", { class: "grid grid-4" }, field("Certificate expires within (days)", f.certDays), field("Repeat at most every (minutes)", f.cooldownMin)),
      check("A container's memory keeps growing", f.memGrowth, "It rose steadily for more than a day, by at least 20% and 100 MB a day."),
      h("p", { class: "muted small" }, "Set a threshold to 0 to turn it off. Certificates renew when a third of their lifetime is left (30 days of 90, 15 of 45), so a certificate threshold below that alerts only when renewal fails."),
      h("fieldset", {}, h("legend", {}, "Webhook"), field("URL", f.webhookURL, "Slack, Discord, Mattermost or any JSON endpoint")),
      h("fieldset", {}, h("legend", {}, "Telegram"),
        h("ol", { class: "muted small" },
          h("li", {}, "In Telegram, send /newbot to @BotFather. It gives you the bot token."),
          h("li", {}, "Open a chat with your new bot and send it /start. For a group, add the bot and send /start there. For a channel, make the bot an admin."),
          h("li", {}, "Open https://api.telegram.org/", h("wbr"), "bot<token>/getUpdates in your browser. The chat ID is the number after \"chat\":{\"id\": with its minus sign, if it has one. A public channel can use its @name.")),
        h("div", { class: "grid grid-2" }, field("Bot token", f.telegramToken), field("Chat ID", f.telegramChat, "empty it to turn Telegram off and drop its token"))),
      h("fieldset", {}, h("legend", {}, "ntfy"),
        field("Topic URL", f.ntfyURL, "on ntfy.sh, anyone who knows the topic can read it: choose a name nobody can guess"),
        field("Access token", f.ntfyToken, "only if the topic needs one. It is sent only over https://, or over http:// to a local IP address"), forget),
      h("fieldset", {}, h("legend", {}, "Email"),
        h("div", { class: "form-row" }, field("SMTP host", f.smtpHost), field("Port", f.smtpPort)),
        h("div", { class: "grid grid-2" }, field("Username", f.smtpUser), field("Password", f.smtpPass)),
        h("div", { class: "grid grid-2" }, field("From", f.smtpFrom), field("Send to", f.smtpTo))),
      err, h("div", { class: "form-actions" }, test, save));
    form.addEventListener("submit", async e => {
      e.preventDefault();
      err.textContent = "";
      const body = {};
      for (const [k, el] of Object.entries(f)) body[k] = el.type === "checkbox" ? el.checked : el.type === "number" ? Number(el.value) : el.value.trim();
      await busy(save, async () => {
        try { const r = await node.put("/alerts/settings", body); toast("Alert settings saved"); f.smtpPass.value = ""; showTokens(r); bot?.load(); } catch (ex) { problem(ex); }
      });
    });
    formBox.replaceChildren(form);
  }

  return poll(load, 20000);
}

// telegramBotCard switches the bot on with a PIN. The bot says what takes a server's disk
// and, after the PIN, removes what Docker can rebuild.
function telegramBotCard() {
  const pin = h("input", { type: "password", inputmode: "numeric", autocomplete: "new-password", pattern: "[0-9]{6,12}", required: true });
  const pw = h("input", { type: "password", autocomplete: "current-password", required: true });
  const code = codeField();
  const err = h("div", { class: "error-text", role: "alert" });
  const save = h("button", { class: "primary", type: "submit" }, "Switch on");
  const off = h("button", { type: "button", hidden: true, onclick: e => busy(e.currentTarget, async () => {
    err.textContent = "";
    try { await api.del("/api/telegram-bot"); toast("Telegram bot switched off"); await load(); } catch (ex) { err.textContent = ex.message; }
  }) }, "Switch off");
  const state = h("div", { role: "status" });
  const form = h("form", { class: "form", hidden: true },
    field("Bot PIN", pin, "6 to 12 digits. The bot asks for it before it removes anything. Do not use your password."),
    field("Your password", pw, "The admin password, asked again because the PIN allows removing data from Telegram"),
    code.el, err, h("div", { class: "form-actions" }, off, save));
  form.addEventListener("submit", e => {
    e.preventDefault();
    err.textContent = "";
    busy(save, async () => {
      try {
        await api.put("/api/telegram-bot", { pin: pin.value, password: pw.value, code: code.value });
        pin.value = pw.value = "";
        code.clear();
        toast("Telegram bot switched on");
        await load();
      } catch (ex) {
        err.textContent = ex.message;
        if (!code.asked(ex) && ex.status === 403) pw.focus();
      }
    });
  });
  async function load() {
    try {
      const r = await api.get("/api/telegram-bot");
      form.hidden = !r.ready;
      off.hidden = !r.on;
      save.textContent = r.on ? "Change PIN" : "Switch on";
      state.replaceChildren(!r.ready
        ? h("p", { class: "muted small" }, "To switch it on, first save a bot token and, as the chat ID, your own chat with the bot: a number without a minus sign. In a group, anyone could press its buttons.")
        : r.problem ? h("div", { class: "callout warning" }, h("p", {}, `The bot does not hear from Telegram: ${r.problem}`))
          : h("div", { class: "row" }, badge(r.on ? "good" : "idle", r.on ? "On" : "Off")));
    } catch (ex) { state.replaceChildren(h("p", { class: "error-text" }, ex.message)); }
  }
  load();
  const el = h("div", { class: "card" },
    h("div", { class: "card-head" }, h("h2", {}, "Telegram bot")),
    h("p", { class: "muted small" }, "Send it /storage to see what takes a server's disk. Disk alerts get a button for the same. With the PIN it removes the unused build cache and untagged images, and nothing else."),
    h("div", { class: "stack" }, state, form));
  return { el, load };
}

// ---- Settings -----------------------------------------------------------------------------

// Backup and restore: one JSON file with the servers, apps, domains of every server,
// alerts and allowlist.
const MIN_PASSPHRASE = 12;

function backupForm() {
  // Download: the admin's password again, and a passphrase the file is encrypted with.
  const pw = h("input", { type: "password", autocomplete: "current-password", required: true });
  const code = codeField();
  const pass = h("input", { type: "password", autocomplete: "new-password", minlength: String(MIN_PASSPHRASE), required: true });
  const pass2 = h("input", { type: "password", autocomplete: "new-password", required: true });
  const dlErr = h("div", { class: "error-text", role: "alert" });
  const dlBtn = h("button", { class: "primary", type: "submit" }, icon("download"), "Download encrypted backup");
  const dlNote = h("div", { class: "small", role: "status" });
  const dlForm = h("form", { class: "form" },
    field("Your password", pw, "The admin password, asked again because the file holds every secret"),
    code.el,
    field("Passphrase for the file", pass, `At least ${MIN_PASSPHRASE} characters. Without it the backup cannot be restored: keep it apart from the file.`),
    field("Passphrase again", pass2),
    dlErr, h("div", { class: "row" }, dlBtn), dlNote);
  dlForm.addEventListener("submit", e => {
    e.preventDefault();
    dlErr.textContent = ""; dlNote.replaceChildren();
    if ([...pass.value].length < MIN_PASSPHRASE) { dlErr.textContent = `Choose a passphrase of at least ${MIN_PASSPHRASE} characters.`; pass.focus(); return; }
    if (pass.value !== pass2.value) { dlErr.textContent = "The two passphrases differ."; pass2.focus(); return; }
    busy(dlBtn, async () => {
      try {
        const r = await api.post("/api/backup", { password: pw.value, passphrase: pass.value, code: code.value });
        const blob = new Blob([JSON.stringify(r.file, null, 2)], { type: "application/json" });
        const url = URL.createObjectURL(blob);
        const a = h("a", { href: url, download: r.name || "mg-server-gate-backup.json" });
        document.body.append(a); a.click(); a.remove();
        setTimeout(() => URL.revokeObjectURL(url), 10000);
        pw.value = pass.value = pass2.value = "";
        code.clear();
        if (r.missing?.length) {
          dlNote.replaceChildren(h("div", { class: "callout warning" },
            h("p", {}, "Saved, but the domains of these servers are not in it because they could not be reached:"),
            r.missing.map(m => h("p", { class: "small" }, m))));
        } else toast("Backup downloaded");
      } catch (ex) {
        dlErr.textContent = ex.message;
        if (!code.asked(ex) && ex.status === 403) pw.focus();
      }
    });
  });

  const file = h("input", { type: "file", accept: ".json,application/json" });
  const filePass = h("input", { type: "password", autocomplete: "off" });
  const upBtn = h("button", { class: "danger solid", type: "button" }, "Restore from file");
  const err = h("div", { class: "error-text", role: "alert" });
  const out = h("div", { role: "status" });
  upBtn.onclick = () => busy(upBtn, async () => {
    err.textContent = ""; out.replaceChildren();
    const f = file.files[0];
    if (!f) { err.textContent = "Choose a backup file first."; return; }
    let data;
    try { data = JSON.parse(await f.text()); } catch { err.textContent = "This file is not valid JSON."; return; }
    let counts, body = data;
    if (data?.kind === "mg-server-gate-backup-encrypted") {
      if (!filePass.value) { err.textContent = "This backup is encrypted: enter its passphrase."; filePass.focus(); return; }
      const s = data.summary || {};
      counts = [s.servers || 0, s.apps || 0, s.domains || 0];
      body = { ...data, passphrase: filePass.value };
    } else if (data?.kind === "mg-server-gate-backup") { // made before backups were encrypted
      const core = data.core || {};
      counts = [(core.servers || []).length, (core.apps || []).length,
        Object.values(data.servers || {}).reduce((n, s) => n + (s.domains?.length || 0), 0)];
    } else { err.textContent = "This file is not an MG Server Gate backup."; return; }
    const made = data.created ? new Date(data.created).toLocaleString() : "an unknown date";
    const ok = await confirmDialog({
      title: "Restore this backup?",
      body: `Made ${made}: ${counts[0]} servers, ${counts[1]} apps, ${counts[2]} domains. ` +
        "It replaces the servers, apps, domains, alerts and allowlist that are set up now. Anything added since the backup is removed.",
      confirm: "Restore", danger: true,
    });
    if (!ok) return;
    try {
      const r = await api.post("/api/restore", body);
      filePass.value = "";
      const bad = r.servers.filter(s => !s.ok);
      out.replaceChildren(h("div", { class: "callout" + (bad.length ? " warning" : "") },
        h("p", {}, h("strong", {}, bad.length ? "Restored, with problems on some servers" : "Restored"), ` · ${r.apps} apps`),
        r.servers.map(s => h("p", { class: "small" }, badge(s.ok ? "good" : "critical", s.name), " ",
          s.ok ? `${s.domains} domain${s.domains === 1 ? "" : "s"}` : s.error,
          s.disabled?.length ? ` · switched off until their container exists: ${s.disabled.join(", ")}` : ""))));
      file.value = "";
      toast("Backup restored");
    } catch (ex) {
      err.textContent = ex.message + (ex.body?.output ? ": " + ex.body.output.split("\n")[0] : "");
    }
  });

  return h("div", { class: "form" },
    h("h2", {}, "Backup and restore"),
    h("p", { class: "muted" }, "One file with everything the gate is set up with: servers and their tokens, apps and their deploy keys, the domains of every server, alerts and the allowlist. Certificates are issued again after a restore, and the sign-in stays the one in .env."),
    h("p", { class: "small muted" }, "The file holds secrets (deploy keys, git tokens, SMTP password, the core's certificate), so it is encrypted with a passphrase you choose."),
    dlForm,
    h("h3", {}, "Restore"),
    field("Backup file", file, ".json made by Download backup"),
    field("Passphrase", filePass, "The passphrase the backup was encrypted with (older, unencrypted backups need none)"),
    err, out, h("div", { class: "form-actions" }, upBtn));
}

export function settings(root, app) {
  const ipBox = h("div", { class: "form" }, h("div", { class: "muted" }, "Loading…"));
  root.append(h("div", { class: "page" }, pageHead("Settings", app.user),
    h("div", { class: "card" }, h("div", { class: "form" }, h("h2", {}, "Password"),
      h("p", { class: "muted" }, "The admin password comes from GATE_ADMIN_PASSWORD in the gate's .env file. To change it, edit .env on the server and run: docker compose up -d"))),
    twoFactorCard(),
    h("div", { class: "card" }, ipBox),
    h("div", { class: "card" }, backupForm())));

  (async () => {
    const s = await api.get("/api/security");
    const list = h("textarea", { rows: "4", placeholder: "203.0.113.7\n198.51.100.0/24", spellcheck: "false" }, s.allowlist.join("\n"));
    const err = h("div", { class: "error-text", role: "alert" });
    const btn = h("button", { class: "primary", type: "submit" }, "Save allowlist");
    const yourIP = h("span", { class: "chip" }, s.yourIP);
    const f = h("form", { class: "form" },
      h("h2", {}, "Who can open the gate"),
      h("p", { class: "muted" }, "Only these IPs and ranges can reach the gate's pages. Leave both lists empty to allow everyone (sign-in is still required)."),
      h("div", { class: "row" }, h("span", {}, "Your IP right now:"), yourIP,
        h("button", { class: "sm", type: "button", onclick: () => { if (!list.value.split(/\s+/).includes(s.yourIP)) list.value = (list.value.trim() + "\n" + s.yourIP).trim(); } }, "Add my IP")),
      s.envAllowlist.length ? h("p", { class: "small" }, "Always allowed (from GATE_ALLOWED_IPS on the server): ", s.envAllowlist.map(x => h("span", { class: "chip" }, x))) : null,
      field("Allowed IPs and ranges", list, "one per line"),
      err, h("div", { class: "form-actions" }, btn));
    f.addEventListener("submit", async e => {
      e.preventDefault(); err.textContent = "";
      await busy(btn, async () => {
        try { await api.put("/api/security/allowlist", { allowlist: list.value.split(/[\s,]+/).filter(Boolean) }); toast("Allowlist saved"); } catch (ex) { err.textContent = ex.message; }
      });
    });
    const cf = h("input", { type: "checkbox", checked: s.cloudflare, disabled: s.envCloudflare });
    const cfErr = h("div", { class: "error-text", role: "alert" });
    cf.addEventListener("change", async () => {
      cfErr.textContent = ""; cf.disabled = true;
      try {
        await api.put("/api/security/cloudflare", { enabled: cf.checked });
        toast(cf.checked ? "Cloudflare trusted" : "Cloudflare no longer trusted");
        Object.assign(s, await api.get("/api/security"));
        yourIP.textContent = s.yourIP;
      } catch (ex) { cf.checked = !cf.checked; cfErr.textContent = ex.message; }
      cf.disabled = false;
    });
    ipBox.replaceChildren(f, h("div", { class: "form" },
      h("h2", {}, "Cloudflare"),
      check("Trust Cloudflare", cf, s.envCloudflare ? "Turned on by GATE_CLOUDFLARE on the server." :
        "Turn this on only if the gate's own domain is proxied through Cloudflare (orange cloud). The gate then sees your IP, not Cloudflare's."),
      cfErr));
  })().catch(fail);
}

