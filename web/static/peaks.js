import { h } from "./dom.js";
import { api, node, ApiError, bytes, rate, pct, ago, drawer, empty, toast, fail, busy, confirmDialog } from "./lib.js";

// ---- Peak usage: the busiest moments per server, and what was busy then ----------

export const PEAK_RANGES = [["1h", "1 hour"], ["6h", "6 hours"], ["24h", "24 hours"], ["168h", "7 days"]];

const METRICS = [
  { key: "cpu", label: "CPU", value: p => pct(p.v), who: "procs", use: u => pct(u.cpu) },
  { key: "mem", label: "Memory", value: p => pct(p.v), extra: p => p.bytes ? bytes(p.bytes, true) : "", who: "procs", use: u => bytes(u.mem, true) },
  { key: "netRx", label: "Network in", value: p => rate(p.v, true), who: "containers", use: u => rate(u.netRx, true) },
  { key: "netTx", label: "Network out", value: p => rate(p.v, true), who: "containers", use: u => rate(u.netTx, true) },
];

const when = t => new Date(t * 1000).toLocaleString(undefined, { weekday: "short", hour: "2-digit", minute: "2-digit" });
const whoName = (u, m) => m.who === "procs" ? (u.container ? `${u.name} (${u.container})` : u.name) : u.name;

// peaksCard(servers): servers() returns the dashboard's current list; call
// refresh() after it changes. With single, the list is one server and its column is
// left out. Returns { el, refresh, destroy }.
export function peaksCard(servers, isOnline, { single = false } = {}) {
  const lead = single ? 0 : 1; // the Server column
  let range = "24h", data = new Map(), seq = 0;
  const body = h("tbody", {});
  const note = h("p", { class: "muted small", style: "margin: 8px 0 0" },
    "CPU and memory list the processes using the most at the peak; network lists containers, since Linux keeps no per-process traffic counters. ",
    "Peaks are recorded from the moment a server runs this version, or since they were last cleared. ",
    "Deploys that pause peak recording are left out.");
  const seg = h("div", { class: "seg", role: "group", "aria-label": "Peak range" });
  const renderSeg = () => seg.replaceChildren(...PEAK_RANGES.map(([k, label]) =>
    h("button", { type: "button", "aria-pressed": String(k === range), onclick: () => { range = k; renderSeg(); refresh(); } }, label)));
  renderSeg();

  const el = h("div", { class: "card" },
    h("div", { class: "card-head" }, h("h2", {}, "Peak usage"), h("span", { class: "sub small" }, "Highest moment per resource, and its top consumer"), h("span", { class: "spacer" }), seg,
      h("button", { type: "button", class: "ghost sm", onclick: e => clearPeaks(e.currentTarget, servers().filter(isOnline)) }, "Clear peaks")),
    h("div", { class: "table-wrap" }, h("table", { class: "compare peaks" },
      h("thead", {}, h("tr", {}, single ? null : h("th", {}, "Server"), METRICS.map(m => h("th", {}, m.label)), h("th", {}, ""))), body)),
    note);

  async function refresh() {
    const list = servers();
    const my = ++seq;
    el.classList.add("loading");
    const res = await Promise.allSettled(list.map(s => isOnline(s)
      ? api.get(`/api/s/${encodeURIComponent(s.id)}/metrics/peaks?range=${range}&n=5`)
      : Promise.reject(new Error("offline"))));
    if (my !== seq) return;
    data = new Map(list.map((s, i) => [s.id, res[i].status === "fulfilled" ? res[i].value.peaks : { error: res[i].reason }]));
    el.classList.remove("loading");
    render();
  }

  function render() {
    const list = servers();
    if (!list.length) { body.replaceChildren(h("tr", {}, h("td", { colspan: METRICS.length + 1 + lead }, empty("No servers", "")))); return; }
    body.replaceChildren(...list.map(s => {
      const d = data.get(s.id);
      const err = !d ? "Loading…" : d.error ? errText(s, d.error) : null;
      if (err) return h("tr", { class: "off" }, single ? null : h("td", {}, s.name), h("td", { colspan: METRICS.length + 1, class: "muted" }, err));
      return h("tr", {},
        single ? null : h("td", {}, h("a", { class: "cell-main", href: `#/${encodeURIComponent(s.id)}/overview` }, s.name)),
        METRICS.map(m => peakCell(m, d[m.key]?.[0])),
        h("td", { class: "num" }, h("button", { type: "button", class: "ghost sm", onclick: () => details(s, d) }, "All peaks")));
    }));
  }

  function errText(s, e) {
    if (!isOnline(s)) return "Not reporting";
    if (e instanceof ApiError && e.status === 404) return "Update this server's agent to record peaks";
    return "Could not load peaks: " + (e?.message || e);
  }

  // clearPeaks forgets the recorded peaks on the given servers, so recording
  // starts over from now. Returns whether anything was cleared.
  async function clearPeaks(btn, list) {
    if (!list.length) { toast("No server is reporting", "err"); return false; }
    const names = list.length === 1 ? list[0].name : `all ${list.length} reporting servers`;
    if (!await confirmDialog({ title: `Clear peaks on ${names}?`, danger: true, confirm: "Clear peaks",
      body: "Every recorded peak, for all ranges, is deleted. Recording starts again from now." })) return false;
    return busy(btn, async () => {
      const res = await Promise.allSettled(list.map(s => api.del(`/api/s/${encodeURIComponent(s.id)}/metrics/peaks`)));
      const failed = res.map((r, i) => r.status === "rejected" ? [list[i], r.reason] : null).filter(Boolean);
      refresh();
      if (!failed.length) { toast(list.length === 1 ? "Peaks cleared" : `Peaks cleared on ${list.length} servers`); return true; }
      const outdated = failed.some(([, e]) => e instanceof ApiError && e.status === 404);
      fail(new Error(`Could not clear peaks on ${failed.map(([s]) => s.name).join(", ")}` + (outdated ? " (update the agent to clear peaks)" : "")));
      return failed.length < list.length;
    });
  }

  function details(s, d) {
    const label = PEAK_RANGES.find(r => r[0] === range)[1];
    const dr = drawer(`Peaks · ${s.name}`,
      h("div", { class: "row", style: "display: flex; gap: 8px; align-items: baseline" },
        h("p", { class: "muted", style: "margin: 0; flex: 1" }, `Highest moments in the last ${label}, highest first.`),
        isOnline(s) ? h("button", { type: "button", class: "ghost sm", onclick: async e => { if (await clearPeaks(e.currentTarget, [s])) dr.close(); } }, "Clear peaks") : null),
      METRICS.map(m => h("section", { class: "stack", style: "margin-top: 16px" }, h("h3", {}, m.label), peakTable(m, d[m.key] || []))));
  }

  return { el, refresh, destroy: () => { seq++; } };
}

// clearContainerPeaks forgets the peaks of one container on the current server, or of
// all its containers without a name. Returns whether they were cleared.
export async function clearContainerPeaks(btn, name) {
  if (!await confirmDialog({ title: `Clear peaks of ${name || "every container"}?`, danger: true, confirm: "Clear peaks",
    body: "The recorded peaks, for all ranges, are deleted. Recording starts again from now. The server's own peaks are kept." })) return false;
  let done = false;
  await busy(btn, async () => {
    try {
      await node.del(name ? `/metrics/container/${encodeURIComponent(name)}/peaks` : "/metrics/containers/peaks");
      toast("Peaks cleared");
      done = true;
    } catch (e) {
      fail(e instanceof ApiError && e.status === 404 ? new Error("Update this server's agent to clear container peaks") : e);
    }
  });
  return done;
}

// containerPeaks(name) is the peaks card of one container on the current server.
// Returns { el, refresh }.
export function containerPeaks(name) {
  let range = "24h", seq = 0;
  const body = h("div", {}, h("p", { class: "muted" }, "Loading…"));
  const seg = h("div", { class: "seg", role: "group", "aria-label": "Peak range" });
  const renderSeg = () => seg.replaceChildren(...PEAK_RANGES.map(([k, label]) =>
    h("button", { type: "button", "aria-pressed": String(k === range), onclick: () => { range = k; renderSeg(); refresh(); } }, label)));
  renderSeg();
  const value = (m, p) => m.key === "mem" ? bytes(p.v, true) : m.value(p); // a container's memory peak is in bytes

  async function refresh() {
    const my = ++seq;
    try {
      const { peaks } = await node.get(`/metrics/container/${encodeURIComponent(name)}/peaks?range=${range}`);
      if (my !== seq) return;
      body.replaceChildren(h("div", { class: "table-wrap" }, h("table", { class: "peak-list" },
        h("thead", {}, h("tr", {}, h("th", {}, "Resource"), h("th", {}, "Highest"), h("th", {}, "Next highest"))),
        h("tbody", {}, METRICS.map(m => {
          const [top, ...rest] = peaks[m.key] || [];
          return h("tr", {}, h("td", {}, m.label),
            h("td", {}, top ? [h("strong", {}, value(m, top)), h("div", { class: "cell-sub", title: new Date(top.t * 1000).toLocaleString() }, `${when(top.t)} · ${ago(top.t)}`)]
              : h("span", { class: "muted" }, "No peak yet")),
            h("td", {}, rest.length ? rest.map(p => h("div", { class: "small" }, value(m, p), h("span", { class: "muted" }, ` · ${when(p.t)}`))) : h("span", { class: "muted" }, "–")));
        })))));
    } catch (e) {
      if (my !== seq) return;
      body.replaceChildren(h("p", { class: "muted" }, e instanceof ApiError && e.status === 404
        ? "Update this server's agent to record container peaks" : "Could not load peaks: " + (e?.message || e)));
    }
  }

  const el = h("div", { class: "card" },
    h("div", { class: "card-head" }, h("h2", {}, "Peak usage"), h("span", { class: "spacer" }), seg,
      h("button", { type: "button", class: "ghost sm", onclick: async e => { if (await clearContainerPeaks(e.currentTarget, name)) refresh(); } }, "Clear peaks")),
    body);
  return { el, refresh };
}

function peakCell(m, p) {
  if (!p) return h("td", { class: "muted" }, "No peak yet");
  const top = (p[m.who] || [])[0];
  return h("td", { class: "peak" },
    h("div", { class: "bar-val" }, h("strong", {}, m.value(p)), m.extra ? h("span", {}, m.extra(p)) : null),
    h("div", { class: "cell-sub", title: new Date(p.t * 1000).toLocaleString() }, `${when(p.t)} · ${ago(p.t)}`),
    top ? h("div", { class: "cell-sub top", title: top.cmd || null }, "Top: ", h("span", { class: "mono" }, whoName(top, m)), ` ${m.use(top)}`) : null);
}

function peakTable(m, peaks) {
  if (!peaks.length) return h("p", { class: "muted" }, "No peak recorded in this range yet.");
  const cpuOrMem = m.who === "procs";
  return h("div", { class: "table-wrap" }, h("table", { class: "peak-list" },
    h("thead", {}, h("tr", {}, h("th", {}, "When"), h("th", { class: "num" }, m.label),
      h("th", {}, cpuOrMem ? "Top processes at that moment" : "Top containers at that moment"))),
    h("tbody", {}, peaks.map(p => {
      const who = p[m.who] || [];
      return h("tr", {},
        h("td", {}, when(p.t), h("div", { class: "cell-sub" }, ago(p.t))),
        h("td", { class: "num" }, m.value(p), m.extra?.(p) ? h("div", { class: "cell-sub" }, m.extra(p)) : null),
        h("td", {}, who.length
          ? h("ol", { class: "procs" }, who.map(u => h("li", { title: u.cmd || null },
            h("span", { class: "mono" }, whoName(u, m)),
            h("span", { class: "muted" }, ` ${m.use(u)}`),
            cpuOrMem ? h("span", { class: "muted small" }, ` · ${m.key === "cpu" ? bytes(u.mem, true) : pct(u.cpu)} · pid ${u.pid}`) : null,
            u.cmd && u.cmd !== u.name ? h("div", { class: "cell-sub mono" }, u.cmd) : null)))
          : h("span", { class: "muted" }, cpuOrMem ? "No process data" : "No container traffic (host-network processes are not attributed)")));
    }))));
}
