import { h, icon } from "./dom.js";
import { node, current, ApiError, bytes, pct, fail, busy, badge, drawer, empty, field, confirmDialog, meter, poll, toast } from "./lib.js";

// Where a server's memory is, split by kind, then by container and program, and what can
// be done about it: suggestions, and stopping, starting or limiting what uses it.

// Free is left out of the bar's fills: it is the empty part of the track.
const PARTS = [
  ["containers", "s1", "Containers", "Memory the processes inside containers hold"],
  ["programs", "s2", "Programs on the host", "Services and programs that run outside containers"],
  ["kernel", "s3", "Kernel", "The system's own tables and buffers"],
  ["shared", "s4", "Shared and tmpfs", "Files kept in memory, and shared memory not counted under a program below"],
  ["other", "other", "Other", "What Linux keeps in reserve, device drivers and huge pages"],
  ["cache", "cache", "File cache", "Recently read files. Handed back as soon as a program needs the memory."],
  ["free", "free", "Free", "Not used for anything"],
];

const KIND = { container: "Container", pm2: "PM2 app", service: "Service", "user-service": "User service", session: "SSH and console logins", program: "Program" };

const LEVEL = { critical: ["critical", "Now"], warning: ["warning", "Watch"], info: ["idle", "Tip"] };

// Services a restart command is not offered for: it would cut the server off, or take
// every container down with it.
const CORE_SERVICE = /^(docker|containerd|sshd?|dbus|systemd-.*|networkd-.*|NetworkManager|user@.*|pm2-.*)$/;

// A service's name goes into a command to copy and run as root, so only a plain one does:
// anything a shell would read, or take for an option, is left out.
const PLAIN_UNIT = /^[A-Za-z0-9_@.:][A-Za-z0-9_@.:-]*$/;

export function memory(root) {
  let data = null, first = true;
  let ctrs = new Map();      // container name -> what GET /containers says about it
  let pm2 = null, pm2At = 0; // PM2's own list of apps; asked for less often, each time takes a helper container
  const restarted = new Set(); // containers restarted or started here whose growth the server still reports, until its next sample
  const open = new Set();    // groups whose processes are shown, kept across refreshes
  const refreshBtn = h("button", { type: "button", onclick: e => busy(e.currentTarget, () => load(true).catch(fail)) }, icon("restart"), "Refresh");
  const status = h("div", { class: "muted" }, "Reading the server's memory…");
  const split = h("div", {});
  const tips = h("div", {});
  const pm2Note = h("p", { class: "muted small mem-note", hidden: true });
  const body = h("tbody", {});
  const stoppedBody = h("tbody", {});
  const stoppedCard = h("div", { class: "card", hidden: true }, h("div", { class: "card-head" }, h("h2", {}, "Stopped"), h("span", { class: "sub" }, "Uses no memory")),
    h("div", { class: "table-wrap" }, h("table", { class: "compare" }, stoppedBody)));
  const content = h("div", { class: "mem-content", hidden: true },
    h("div", { class: "card" }, split),
    h("div", { class: "card" }, h("div", { class: "card-head" }, h("h2", {}, "Suggestions")), tips),
    h("div", { class: "card" }, h("div", { class: "card-head" }, h("h2", {}, "What is using it"), h("span", { class: "sub" }, "Largest first, swap included")),
      h("div", { class: "table-wrap" }, h("table", { class: "compare" },
        h("thead", {}, h("tr", {}, h("th", {}, "Name"), h("th", { class: "bar" }, "Memory and swap"), h("th", { class: "num" }, "In memory"), h("th", { class: "num" }, "In swap"), h("th", {}, h("span", { hidden: true }, "Actions")))), body)),
      pm2Note,
      h("p", { class: "muted small mem-note" }, "Counts what each program holds for itself. The Containers page also counts files a container has read recently, so its numbers are usually higher.")),
    stoppedCard);

  root.append(h("div", { class: "page" },
    h("div", { class: "page-head" }, h("h1", {}, "Memory"), h("span", { class: "spacer" }), refreshBtn), status, content));

  // ---- data ----------------------------------------------------------------------

  async function load(askPM2) {
    const [mem, list] = await Promise.allSettled([node.get("/metrics/memory"), node.get("/containers")]);
    if (mem.status === "rejected") {
      const e = mem.reason;
      if (data) throw e; // keep showing the last reading
      if (e instanceof ApiError && e.status === 404) {
        status.replaceChildren(empty("This server cannot show its memory yet", "Update its agent from the Servers page, then come back."));
        return;
      }
      status.textContent = e.message;
      throw e;
    }
    data = mem.value;
    // An agent from before suggestions sends neither.
    data.tips ||= [];
    for (const g of data.groups) g.id ||= `${g.kind}/${g.name}`;
    const growing = data.tips.filter(t => t.rule === "growing").map(t => t.groups[0]);
    for (const id of restarted) if (!growing.includes(id)) restarted.delete(id);
    if (list.status === "fulfilled") ctrs = new Map(list.value.map(c => [c.name, c]));
    status.hidden = true;
    content.hidden = false;
    if (first && data.groups.length) open.add(data.groups[0].id);
    first = false;
    render();
    // An app PM2 restarted has a new process, so ask again, but not on every poll: one
    // in a crash loop has a new process each time.
    const unknown = data.groups.some(g => g.kind === "pm2" && !appOf(g));
    if (data.pm2?.length && (askPM2 || !pm2 || (unknown && Date.now() - pm2At > 60000))) {
      pm2At = Date.now();
      try { pm2 = (await node.get("/pm2")).daemons; } catch (e) { pm2 = data.pm2.map(d => ({ ...d, apps: [], error: e.message })); }
      render();
    } else if (!data.pm2?.length) pm2 = null;
  }

  function appOf(g) {
    for (const d of pm2 || []) {
      if (d.pid !== g.daemon) continue; // another daemon's word about this process means nothing
      const a = d.apps.find(a => a.pid === g.app);
      if (a) return { daemon: d, ...a };
    }
    return null;
  }

  const nameOf = g => g.kind === "pm2" ? appOf(g)?.name || g.name : g.owner ? `${g.owner} · container ${g.name}` : g.name;

  // ---- actions -------------------------------------------------------------------

  const DONE = { restart: "restarted", stop: "stopped", start: "started", delete: "deleted" };

  async function run(title, warn, label, name, fn) {
    if (title && !await confirmDialog({ title, body: warn, confirm: label, danger: label !== "Restart" })) return;
    try { await fn(); toast(`${name}: ${DONE[label.toLowerCase()]}`); } catch (e) { fail(e); }
    await load(true).catch(fail);
  }

  function ctrAction(c, act) {
    const label = act[0].toUpperCase() + act.slice(1);
    const path = `/containers/${encodeURIComponent(c.id)}`;
    const down = c.nginx ? "Every site this nginx serves will be unavailable until it is back."
      : c.domains?.length ? `${c.domains.join(", ")} will be unavailable until it is back.` : null;
    const warn = act === "delete" ? "The container is deleted. Its volumes and image are kept. If it belongs to a compose project, docker compose up creates it again." : down;
    return run(act === "start" ? null : `${label} ${c.name}?`, warn, label, c.name, async () => { await (act === "delete" ? node.del(path) : node.post(`${path}/${act}`)); restarted.add(`container/${c.name}`); });
  }

  function pm2Action(a, act) {
    const label = act[0].toUpperCase() + act.slice(1);
    const saved = " After the server itself restarts, PM2 goes back to the list it last saved with pm2 save.";
    const warn = { restart: "It is unavailable for a moment.", stop: "It is unavailable until you start it again, from this page or with pm2 start." + saved,
      delete: "PM2 forgets the app. Its files are kept, but starting it again takes pm2 start on the server." + saved }[act];
    return run(act === "start" ? null : `${label} ${a.name}?`, warn, label, a.name,
      () => node.post(`/pm2/${a.daemon.pid}/${a.id}/${act}`, { name: a.name }));
  }

  // What can be done to a group: { restart, stop, limit }, or null for nothing.
  function actionsOf(g) {
    if (g.self || g.owner) return null;
    if (g.kind === "container") {
      const c = ctrs.get(g.name);
      return c ? { restart: () => ctrAction(c, "restart"), stop: () => ctrAction(c, "stop"), limit: () => limitDrawer(c, g) } : null;
    }
    const a = g.kind === "pm2" ? appOf(g) : null;
    return a ? { restart: () => pm2Action(a, "restart"), stop: () => pm2Action(a, "stop") } : null;
  }

  function limitDrawer(c, g) {
    const MB = 1024 * 1024, step = 64;
    const total = Math.floor(data.total / MB);
    const start = Math.min(total, Math.max(128, Math.ceil(2 * (g.mem + g.swap) / MB / step) * step, g.limit ? Math.ceil(1.5 * g.limit / MB / step) * step : 0));
    const input = h("input", { type: "number", min: "16", max: String(total), step: "1", required: true });
    input.value = String(start);
    const line = h("code", {});
    const show = () => { line.textContent = `mem_limit: ${input.value || "…"}m`; };
    input.addEventListener("input", show);
    show();
    const err = h("div", { class: "error-text", role: "alert" });
    const save = h("button", { class: "primary", type: "submit" }, "Set limit");
    const form = h("form", { class: "form" },
      h("p", { class: "muted" }, `It holds ${bytes(g.mem)} in memory and ${bytes(g.swap)} in swap now. ${g.limit ? `Its limit is ${bytes(g.limit)}.` : "It has no limit."}`),
      field("Memory limit in MB", input),
      h("p", { class: "muted" }, "Docker stops the container when it needs more than this, so leave room for busy moments. It applies at once, without a restart."),
      h("p", { class: "muted" }, "Docker forgets it when the container is created again. To keep it, add this to the service in its compose file: ", line),
      err, h("div", { class: "form-actions" }, save));
    const d = drawer(`Memory limit · ${c.name}`, form);
    form.addEventListener("submit", e => {
      e.preventDefault();
      err.textContent = "";
      busy(save, async () => {
        try {
          await node.post(`/containers/${encodeURIComponent(c.id)}/memory-limit`, { memory: Number(input.value) * MB });
          toast(`${c.name}: limit set to ${input.value} MB`);
          d.close();
        } catch (ex) { err.textContent = ex.message; return; }
        await load().catch(fail);
      });
    });
    input.focus();
  }

  // ---- suggestions ---------------------------------------------------------------

  function tipView(t) {
    const groups = (t.groups || []).map(id => data.groups.find(g => g.id === id)).filter(Boolean);
    const g = groups[0], act = g && actionsOf(g);
    const btn = (label, fn) => fn ? h("button", { class: "sm", type: "button", onclick: e => busy(e.currentTarget, async () => fn()) }, label) : null;
    switch (t.rule) {
      case "pressure": return ["Programs are waiting for memory", `In the last 5 minutes, some program was held up ${pct(t.value)} of the time because memory ran short. Stop or restart one of the largest below, or give the server more memory.`];
      case "low": return ["Memory is almost full", `${pct(t.value)} is in use. If it runs out, Linux stops a program to free some.`];
      case "swap-full": return data.pressure >= 0 && data.pressure < 1
        ? [`Swap is ${pct(t.value)} full, but nothing is slowed down by it`, "Linux moved memory that programs rarely touch to disk. There is little room left for a sudden rise, though."]
        : [`Swap is ${pct(t.value)} full`, "Linux has little room left to move memory to disk. If memory fills up too, it stops a program to free some."];
      case "no-swap": return ["This server has no swap", "When memory runs out, Linux can only stop a program. A swap file of 2 to 4 GB gives it room."];
      case "swapped": return g && [`Restarting ${nameOf(g)} frees ${bytes(g.swap)} of swap`, "It holds more in swap than in memory. If it grows back after every restart, it probably leaks memory.", btn("Restart", act?.restart)];
      case "near-limit": return g && [`${nameOf(g)} uses ${pct(t.value)} of its memory limit`, `Docker stops it when it needs more than ${bytes(g.limit)}.`, btn("Change limit", act?.limit), btn("Restart", act?.restart)];
      case "growing": return g && t.growth && !restarted.has(g.id) && [`${nameOf(g)}: memory keeps growing`, growthText(t.growth), btn("Restart", act?.restart), btn(g.limit ? "Change limit" : "Set limit", act?.limit)];
      case "no-limit": return groups.length && [`${groups.length} container${groups.length > 1 ? "s have" : " has"} no memory limit`, "If one of them leaks, it can take all of the server's memory. Pick one to give it a limit:",
        ...groups.slice(0, 8).map(x => btn(x.name, actionsOf(x)?.limit)), groups.length > 8 ? h("span", { class: "muted small" }, `and ${groups.length - 8} more in the list below`) : null];
      case "oom": return [`Linux stopped ${t.value} program${t.value > 1 ? "s" : ""} for lack of memory since the server started`, ["Containers that went over their own limit count too. On the server, ", h("code", {}, "sudo journalctl -k | grep -i oom"), " shows which."]];
    }
    return null; // a rule from a newer agent
  }

  // Why it grows is not known here: a cache that fills up looks the same as a mistake.
  function growthText({ from, to, hours, perHour, limit, limitIn }) {
    const when = limitIn < 1.5 ? "within about an hour" : limitIn < 48 ? `in about ${Math.round(limitIn)} hours` : `in about ${Math.round(limitIn / 24)} days`;
    return [`From ${bytes(from)} to ${bytes(to)} in ${Math.round(hours)} hours, about ${bytes(perHour)} an hour. `,
      limit ? `At this rate it reaches its limit of ${bytes(limit)} ${when}. ` : "It has no memory limit to stop it. ",
      "A restart frees the memory. If it grows again, look for a cache without a maximum size, or something the app never lets go of."];
  }

  function renderTips() {
    const rows = data.tips.map(t => [t, tipView(t)]).filter(([, v]) => v);
    tips.replaceChildren(rows.length ? h("ul", { class: "mem-tips" }, rows.map(([t, [title, text, ...btns]]) => h("li", {},
      badge(...(LEVEL[t.level] || LEVEL.info)), h("div", {}, h("strong", {}, title), h("div", { class: "muted" }, text)), btns)))
      : h("div", { class: "muted" }, "Nothing needs your attention."));
  }

  // ---- page ----------------------------------------------------------------------

  const iconBtn = (ic, label, name, cls, fn) => h("button", { class: "ghost icon sm " + cls, type: "button", title: label, "aria-label": `${label} ${name}`, onclick: e => busy(e.currentTarget, async () => fn()) }, icon(ic));

  function render() {
    const d = data, share = v => d.total ? (v / d.total) * 100 : 0;
    split.replaceChildren(
      h("div", { class: "card-head" }, h("h2", {}, `${bytes(d.used)} of ${bytes(d.total)} in use`), h("span", { class: "sub" }, pct(share(d.used))),
        h("span", { class: "spacer" }), h("span", { class: "sub" }, d.swapTotal ? `Swap ${bytes(d.swapUsed)} of ${bytes(d.swapTotal)}` : "No swap")),
      h("div", { class: "mem-bar", "aria-hidden": "true" }, PARTS.filter(([k]) => k !== "free" && d[k] > 0).map(([k, cls, label]) => {
        const seg = h("span", { class: "swatch " + cls, title: `${label}: ${bytes(d[k])} (${pct(share(d[k]))})` });
        seg.style.width = share(d[k]) + "%";
        return seg;
      })),
      h("dl", { class: "mem-parts" }, PARTS.map(([k, cls, label, hint]) => h("div", {},
        h("dt", {}, h("i", { class: "swatch " + cls }), label),
        h("dd", {}, h("strong", {}, bytes(d[k])), " ", h("span", { class: "muted" }, pct(share(d[k]))), h("div", { class: "cell-sub" }, hint))))));
    renderTips();
    const errs = (pm2 || []).filter(x => x.error);
    pm2Note.hidden = !errs.length;
    pm2Note.textContent = errs.map(x => `Could not ask PM2 (${x.home}) for its apps, so they show without names and buttons: ${x.error}`).join(" ");

    const max = Math.max(0, ...d.groups.map(g => g.mem + g.swap));
    const cells = (mem, swap) => [
      h("td", { class: "bar" }, h("div", { class: "bar-val" }, h("span", {}, bytes(mem + swap))), meter(max ? ((mem + swap) / max) * 100 : 0, 101, 101)),
      h("td", { class: "num" }, bytes(mem)),
      h("td", { class: "num" }, swap ? bytes(swap) : "–")];
    const focused = body.contains(document.activeElement) ? document.activeElement.dataset.key : null;
    body.replaceChildren(...(d.groups.length ? d.groups.flatMap(g => groupRows(g, cells))
      : [h("tr", {}, h("td", { colspan: "5" }, empty("No processes found", "The gate reads them from the host's /proc.")))]));
    if (focused) [...body.querySelectorAll("button")].find(b => b.dataset.key === focused)?.focus();
    renderStopped();
  }

  function groupRows(g, cells) {
    const isOpen = open.has(g.id), name = nameOf(g), act = actionsOf(g);
    const toggle = h("button", { class: "ghost sm mem-toggle", type: "button", "data-key": g.id, "aria-expanded": String(isOpen), "aria-label": `Processes of ${name}`,
      onclick: () => { isOpen ? open.delete(g.id) : open.add(g.id); render(); } }, `${g.count} process${g.count > 1 ? "es" : ""}`, h("span", { "aria-hidden": "true" }, isOpen ? "▾" : "▸"));
    const restarts = g.kind === "pm2" ? appOf(g)?.restarts : 0;
    const note = [g.owner ? `Container in ${g.owner}'s own Docker or Podman, which the gate cannot control` : KIND[g.kind] || g.kind, g.self ? (current.id === "local" ? "this gate" : "the agent") : null, g.limit ? `limit ${bytes(g.limit)}` : null,
      restarts ? `restarted ${restarts} time${restarts > 1 ? "s" : ""}` : null].filter(Boolean).join(" · ");
    const rows = [h("tr", {}, h("td", {}, h("div", { class: "cell-main" }, h("span", { class: "mem-name" }, name), " ", toggle), h("div", { class: "cell-sub" }, note)), cells(g.mem, g.swap),
      h("td", {}, act ? h("div", { class: "actions" }, act.limit ? iconBtn("gauge", "Set memory limit", name, "", act.limit) : null,
        iconBtn("restart", "Restart", name, "", act.restart), iconBtn("stop", "Stop", name, "", act.stop)) : null))];
    if (!isOpen) return rows;
    const sub = (title, note, mem, swap) => h("tr", { class: "sub-row" }, h("td", {}, h("div", { class: "cell-main" }, title), note ? h("div", { class: "cell-sub" }, note) : null), cells(mem, swap), h("td", {}));
    for (const p of g.procs) rows.push(sub(h("span", { class: "mono mem-cmd" }, p.cmd || p.name), `PID ${p.pid}`, p.mem, p.swap));
    if (g.shared) rows.push(sub("Shared between its processes", "Counted once", g.shared, 0));
    const rest = g.count - g.procs.length;
    if (rest > 0) {
      const sum = f => g.procs.reduce((n, p) => n + p[f], 0);
      rows.push(sub(`${rest} smaller process${rest > 1 ? "es" : ""}`, null, Math.max(0, g.mem - g.shared - sum("mem")), Math.max(0, g.swap - sum("swap"))));
    }
    if (g.kind === "service" && PLAIN_UNIT.test(g.name) && !CORE_SERVICE.test(g.name)) {
      rows.push(h("tr", { class: "sub-row" }, h("td", { colspan: "5", class: "muted small" }, "The gate does not control system services. To restart this one, run on the server: ", h("code", {}, `sudo systemctl restart ${g.name}`))));
    }
    return rows;
  }

  function renderStopped() {
    const row = (name, note, act, removable) => h("tr", {},
      h("td", {}, h("div", { class: "cell-main" }, name), h("div", { class: "cell-sub" }, note)),
      h("td", {}, h("div", { class: "actions" }, iconBtn("play", "Start", name, "", () => act("start")),
        removable ? iconBtn("trash", "Delete", name, "danger", () => act("delete")) : null)));
    const rows = [...ctrs.values()].filter(c => c.state === "exited" || c.state === "created").map(c => row(c.name, `Container · ${c.status}`, a => ctrAction(c, a), !c.self && !c.nginx));
    for (const d of pm2 || []) for (const a of d.apps) {
      if (a.status === "stopped" || a.status === "errored") rows.push(row(a.name, `PM2 app · ${a.status}`, x => pm2Action({ daemon: d, ...a }, x), !a.module));
    }
    stoppedCard.hidden = !rows.length;
    stoppedBody.replaceChildren(...rows);
  }

  return poll(load, 30000);
}
