import { h, svg, icon } from "./dom.js";
import { api, ago, daysLeft, toast, fail, busy, confirmDialog, drawer, badge, empty, field, check, poll } from "./lib.js";

// ---- Uptime: addresses the core opens every minute -------------------------------

const STATES = {
  up: ["good", "Up"], down: ["critical", "Down"], failing: ["warning", "Failing"], waiting: ["idle", "Not checked yet"],
  unknown: ["idle", "Unknown"], gone: ["idle", "Not checked"], off: ["idle", "Paused"],
};
const ORDER = ["down", "failing", "unknown", "waiting", "up", "gone", "off"];
const SHOWN = 200; // rows of names not watched yet; the filter finds the rest

// 100% only when nothing failed: 99.996% must not read as perfect.
const share = v => (v < 0 ? "–" : v === 100 ? "100%" : `${(Math.floor(v * 100) / 100).toFixed(2)}%`);
const clock = t => new Date(t * 1000).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });
// fetch says "Failed to fetch" when the panel itself does not answer.
const problem = e => (e.status ? e.message : "The panel does not answer. Check that the core is running, then try again.");
const plural = (n, one, many = one + "s") => `${n} ${n === 1 ? one : many}`;

export function uptime(root) {
  let data = null, last = "", names = null, unread = [], namesError = "", alive = true, q = "", held = null, lost = 0, soon = null;
  const sub = h("span", { class: "sub" }, "The core opens each address every minute");
  const addBtn = h("button", { class: "primary", type: "button", onclick: () => edit(null) }, icon("plus"), "Add address");
  const title = h("h1", { tabindex: "-1" }, "Uptime");
  const notes = h("div", { class: "stack", hidden: true }), body = h("div", {}), others = h("div", { class: "stack" });
  const search = h("input", { type: "search", placeholder: "Filter by name or server", "aria-label": "Filter names that are not watched", hidden: true,
    oninput: e => { q = e.target.value.trim().toLowerCase(); renderNames(); } });
  search.style.width = "260px";
  body.append(h("p", { class: "muted" }, "Loading…"));
  root.append(h("div", { class: "page" }, h("div", { class: "page-head" }, title, sub, h("span", { class: "spacer" }), addBtn),
    notes, body, search, others));

  const keyed = (box, key) => [...box.querySelectorAll("[data-key]")].find(el => el.getAttribute("data-key") === key);
  const noFocus = () => !document.activeElement || document.activeElement === document.body;

  // Rebuilding a list must not throw a keyboard user out of it.
  function replace(box, ...kids) {
    const at = box.contains(document.activeElement) ? document.activeElement.getAttribute("data-key")
      : held && noFocus() && keyed(box, held) ? held : null;
    box.replaceChildren(...kids);
    if (at) (keyed(box, at) || title).focus();
  }

  // busy() disables the button, and a disabled button loses the focus: give it back.
  async function press(btn, fn) {
    const key = document.activeElement === btn ? btn.getAttribute("data-key") : null;
    held = key;
    try { await busy(btn, fn); } finally {
      if (key && held === key) {
        held = null;
        if (alive && noFocus()) (keyed(root, key) || title).focus();
      }
    }
  }

  function take(d) {
    if (lost) { lost = 0; last = ""; if (namesError) loadNames(); }
    const s = JSON.stringify(d);
    if (s === last) return;
    last = s; data = d;
    render();
  }

  const load = async () => {
    try { const d = await api.get("/api/uptime"); if (alive) take(d); }
    catch (e) {
      if (alive && !data) body.replaceChildren(h("p", { class: "error-text", role: "alert" }, problem(e)));
      else if (alive && !lost && e.status !== 401) { lost = Date.now(); renderNotes(); }
      throw e;
    }
  };

  // The first try of a new or changed check takes a moment. Do not wait for the next poll.
  const loadSoon = () => { clearTimeout(soon); soon = setTimeout(() => load().catch(() => {}), 2000); };

  async function loadNames() {
    try {
      const r = await api.get("/api/uptime/names");
      if (!alive) return;
      names = r.names; unread = r.unread; namesError = "";
    } catch (e) {
      if (!alive) return;
      namesError = problem(e);
      if (e.status === 401) return;
    }
    renderNames();
    if (data && !data.checks.length) render();
  }

  // change runs a request that answers with the new state.
  async function change(req, done) {
    try { take(await req()); if (done) toast(done); }
    catch (e) { fail(e.status ? e : new Error(problem(e))); load().catch(() => {}); return; }
    if (alive) loadSoon();
    await loadNames();
  }

  // ---- the watched addresses ------------------------------------------------------

  function renderNotes() {
    notes.hidden = !lost && !data.offline;
    notes.replaceChildren(...[
      lost ? h("div", { class: "callout critical", role: "status" }, h("h3", {}, "The panel does not answer"),
        h("p", {}, `Below is what it said last, before ${new Date(lost).toLocaleTimeString()}. While the core is stopped, nothing is checked.`)) : null,
      data.offline ? h("div", { class: "callout critical", role: "status" }, h("h3", {}, "The core seems to be offline"),
        h("p", {}, `Since ${new Date(data.offline).toLocaleString()} none of the watched sites answers, and the core can't look up their names or has no route. This time does not count as downtime of the sites.`)) : null,
    ].filter(Boolean));
  }

  function render() {
    const list = data.checks.slice().sort((a, b) => ORDER.indexOf(a.state) - ORDER.indexOf(b.state) || a.name.localeCompare(b.name));
    const count = s => list.filter(c => c.state === s).length;
    const down = count("down");
    sub.textContent = list.length ? [down && `${down} down`, count("failing") && `${count("failing")} failing`, `${count("up")} up`].filter(Boolean).join(", ") + `, of ${plural(list.length, "address", "addresses")}`
      : "The core opens each address every minute";
    renderNotes();
    if (!list.length) {
      const all = pickAll("domain");
      replace(body, h("div", { class: "card" }, empty("Nothing is watched yet",
        "The core can open your domains every minute, tell you when one stops answering, and keep its uptime. Alerts use the webhook and email of the core's Alerts page.",
        h("div", { class: "row" }, all.length ? watchAll(all, "Watch all domains", "primary") : null,
          h("button", { type: "button", "data-key": "add", onclick: () => edit(null) }, "Add an address by hand")))));
      return;
    }
    replace(body, h("div", { class: "card table-wrap" }, h("table", { class: "up-table" },
      h("thead", {}, h("tr", {}, h("th", {}, "Address"), h("th", {}, "State"), h("th", {}, "Response"), h("th", {}, "Last 24 hours"), h("th", {}, "30 days"),
        h("th", {}, h("span", { hidden: true }, "Actions")))),
      h("tbody", {}, list.map(row)))));
  }

  function row(c) {
    const act = (text, fn, cls = "") => h("button", { class: "ghost sm " + cls, type: "button", "aria-label": `${text} ${c.name}`, "data-key": `${text}:${c.id}`,
      onclick: e => press(e.currentTarget, fn) }, text);
    const [kind, label] = STATES[c.state] || ["idle", c.state];
    return h("tr", {},
      h("td", {}, h("a", { class: "cell-main up-name", href: c.url, target: "_blank", rel: "noopener noreferrer", "data-key": `open:${c.id}` }, c.name),
        h("div", { class: "cell-sub" }, [c.kind === "url" ? "added by hand" : c.serverName || "removed server", c.expect && `expects HTTP ${c.expect}`, c.mute && "no alerts"].filter(Boolean).join(" · ")),
        c.certSoon ? h("div", {}, badge("warning", certText(c))) : null),
      h("td", { class: "up-state" }, badge(kind, label), h("div", { class: c.state === "down" ? "error-text" : "cell-sub" }, stateText(c))),
      h("td", {}, c.ms && ["up", "failing"].includes(c.state) && !c.reason ? `${c.ms} ms` : "–", h("div", { class: "cell-sub" }, c.avgMs ? `average ${c.avgMs} ms` : null)),
      h("td", {}, bar(c), h("div", { class: "cell-sub" }, `${share(c.day)} in 24 hours`)),
      h("td", {}, share(c.month), h("div", { class: "cell-sub" }, "in 30 days")),
      h("td", {}, h("div", { class: "actions" },
        toggle(!c.off, `Check ${c.name}`, `on:${c.id}`, c.off ? "Off" : "On", btn => press(btn, () => put(c, { off: !c.off }))),
        act("Details", () => details(c)), act("Edit", () => edit(c)), act("Remove", () => remove(c), "danger"))));
  }

  const put = (c, v) => change(() => api.put(`/api/uptime/checks/${encodeURIComponent(c.id)}`, v));

  async function remove(c) {
    if (!await confirmDialog({ title: `Stop watching ${c.name}?`, body: "Its uptime history is deleted. The site itself is not touched. To keep the history, switch the check off instead.", confirm: "Remove", danger: true })) return;
    await change(() => api.del(`/api/uptime/checks/${encodeURIComponent(c.id)}`), `${c.name} is no longer watched`);
  }

  // The last 24 hours in half hours. A failed one is taller, not only red.
  function bar(c) {
    const bad = c.bars.map((v, i) => (v >= 0 && v < 100 ? i : -1)).filter(i => i >= 0);
    const from = i => clock(data.barsStart + i * data.barSecs);
    const text = c.day < 0 ? "No results in the last 24 hours" : `Last 24 hours: ${share(c.day)} up. ` + (bad.length
      ? `Failed between ${bad.slice(0, 5).map(i => `${from(i)} and ${from(i + 1)}`).join(", ")}${bad.length > 5 ? `, and in ${bad.length - 5} more half hours` : ""}.` : "No failed tries.");
    return h("div", { role: "img", "aria-label": text, title: text }, svg("svg", { class: "up-bar", viewBox: `0 0 ${c.bars.length * 4} 20`, preserveAspectRatio: "none", "aria-hidden": "true" },
      c.bars.map((v, i) => svg("rect", { x: i * 4, width: 3, y: v < 0 ? 16 : v < 100 ? 0 : 5, height: v < 0 ? 4 : v < 100 ? 20 : 15, class: v < 0 ? "none" : v < 100 ? "bad" : null }))));
  }

  // ---- names nothing watches yet --------------------------------------------------

  // One name per domain: its first, unless that is a wildcard. The others usually go to
  // the same app, and each has its own switch.
  function pickAll(kind) {
    const list = (names || []).filter(n => n.kind === kind), seen = new Set();
    return list.filter(n => {
      const plain = /^[a-z0-9][a-z0-9.-]*$/.test(n.primary);
      if (plain) return n.name === n.primary;
      const key = `${n.server} ${n.primary}`;
      return !seen.has(key) && seen.add(key);
    });
  }

  const watch = list => change(() => api.post("/api/uptime/watch", { names: list.map(n => ({ server: n.server, name: n.name })) }),
    list.length === 1 ? `Watching ${list[0].name}` : `Watching ${list.length} more addresses`);

  const watchAll = (list, text, cls = "") => h("button", { type: "button", class: cls, "data-key": "all:" + text, onclick: e => press(e.currentTarget, () => watch(list)) }, `${text} (${list.length})`);

  function renderNames() {
    const all = names || [];
    search.hidden = all.length <= 15;
    const shown = search.hidden || !q ? all : all.filter(n => n.name.includes(q) || n.serverName.toLowerCase().includes(q));
    const card = (kind, head, note, button) => {
      const list = shown.filter(n => n.kind === kind), picks = pickAll(kind);
      if (!list.length) return null;
      return h("div", { class: "card table-wrap" },
        h("div", { class: "card-head" }, h("h2", {}, head), h("span", { class: "sub" }, note), h("span", { class: "spacer" }), picks.length ? watchAll(picks, button) : null),
        h("table", {}, h("thead", {}, h("tr", {}, h("th", {}, "Name"), h("th", {}, "Server"), h("th", {}, "Watch"))),
          h("tbody", {}, list.slice(0, SHOWN).map(n => h("tr", {},
            h("td", {}, h("div", { class: "cell-main up-name" }, n.name), n.name !== n.primary ? h("div", { class: "cell-sub" }, `another name of ${n.primary}`) : null),
            h("td", {}, n.serverName), h("td", {}, toggle(false, `Watch ${n.name}`, `watch:${n.name}`, "Off", btn => press(btn, () => watch([n])))))))),
        list.length > SHOWN ? h("p", { class: "muted small" }, `${list.length - SHOWN} more: use the filter to find them.`) : null);
    };
    replace(others, ...[
      names || namesError ? null : h("p", { class: "muted" }, "Looking for the domains of your servers…"),
      namesError ? h("p", { class: "error-text", role: "alert" }, `Could not list the domains of your servers: ${namesError}`) : null,
      card("domain", "Domains not watched", "managed by the gate", "Watch all domains"),
      card("site", "Other sites not watched", "served by your servers' nginx, view only", "Watch all other sites"),
      names && all.length && !shown.length ? h("p", { class: "muted" }, "No names match the filter.") : null,
      ...unread.map(u => h("p", { class: "muted small" }, `Could not read the names on ${u.serverName}: ${u.error}`)),
    ].filter(Boolean));
  }

  // ---- add and edit -----------------------------------------------------------------

  function edit(c) {
    const byHand = !c || c.kind === "url";
    const addr = byHand
      ? h("input", { type: "text", inputmode: "url", required: true, value: c?.url || "", placeholder: "https://example.com/health", spellcheck: "false", maxlength: "2000" })
      : h("input", { type: "text", value: c.path, placeholder: "/", spellcheck: "false", maxlength: "1500" });
    const expect = h("input", { type: "number", min: "200", max: "599", value: c?.expect ? String(c.expect) : "", placeholder: "any below 500" });
    const alert = h("input", { type: "checkbox", checked: !c?.mute });
    const err = h("div", { class: "error-text", role: "alert" });
    const save = h("button", { class: "primary", type: "submit" }, c ? "Save changes" : "Start watching");
    const form = h("form", { class: "form" },
      byHand ? field("Address", addr, "http:// or https://, reached from the core")
        : [h("p", { class: "muted" }, "The core opens ", h("strong", {}, new URL(c.url).host), " and follows the domain when it gets HTTPS or moves to another server."), field("Path", addr, "a page that shows the app works")],
      field("Expected HTTP status", expect, "empty: any below 500 is up, also 401, 403 and redirects"),
      check("Alert me", alert, "When it is down 3 times in a row, and when it is back. Uses the webhook and email of the core's Alerts page."),
      err, h("div", { class: "form-actions" }, h("button", { type: "button", onclick: () => dr.close() }, "Cancel"), save));
    const dr = drawer(c ? `Edit ${c.name}` : "Watch an address", form);
    addr.focus();
    form.addEventListener("input", () => { err.textContent = ""; });
    form.addEventListener("submit", e => {
      e.preventDefault(); err.textContent = "";
      const v = { [byHand ? "url" : "path"]: addr.value.trim(), expect: Number(expect.value) || 0, mute: !alert.checked };
      busy(save, async () => {
        try {
          const d = c ? await api.put(`/api/uptime/checks/${encodeURIComponent(c.id)}`, v) : await api.post("/api/uptime/checks", v);
          dr.close();
          toast(c ? "Saved" : "Watching it from now on");
          if (alive) { take(d); loadNames(); loadSoon(); }
        } catch (ex) { err.textContent = problem(ex); }
      });
    });
  }

  const stop = poll(load, 15000);
  loadNames();
  return () => { alive = false; stop(); clearTimeout(soon); };
}

function stateText(c) {
  switch (c.state) {
    case "down": return `${c.reason}, since ${new Date(c.since).toLocaleString()}`;
    case "failing": return c.reason + (c.fails ? `. Trying again (${Math.min(c.fails, 3)} of 3 failed)` : ". Trying again");
    case "unknown": return "the core itself seems to be offline";
    case "gone": return "the domain is switched off or was removed from its server";
    case "off": return "switched off here";
    case "waiting": return "the first try comes within a minute";
  }
  return `HTTP ${c.status}, ${ago(c.checked)}`;
}

function certText(c) {
  const d = daysLeft(c.certEnd);
  return d < 0 ? "Certificate has expired" : `Certificate ends in ${plural(d, "day")}`;
}

// A switch, see the auto-deploy switch of an app.
function toggle(on, label, key, text, fn) {
  const btn = h("button", { type: "button", class: "switch", role: "switch", "aria-checked": String(on), "aria-label": label, "data-key": key },
    h("span", { class: "switch-track", "aria-hidden": "true" }, h("span", { class: "switch-thumb" })), h("span", {}, text));
  btn.onclick = () => fn(btn);
  return btn;
}

function details(c) {
  const day = i => new Date(Date.now() - (c.days.length - 1 - i) * 86400000).toISOString().slice(0, 10);
  const rows = c.days.map((v, i) => [day(i), v]).filter(([, v]) => v >= 0).reverse();
  drawer(c.name,
    h("p", { class: "mono" }, c.url),
    h("p", {}, badge(...(STATES[c.state] || ["idle", c.state])), " ", stateText(c)),
    daysLeft(c.certEnd) === null ? null : h("p", {}, `${certText(c)} (${new Date(c.certEnd).toLocaleDateString()}).`),
    h("h3", {}, "Uptime per day (UTC)"),
    rows.length ? h("div", { class: "table-wrap" }, h("table", {}, h("thead", {}, h("tr", {}, h("th", {}, "Day"), h("th", { class: "num" }, "Up"))),
      h("tbody", {}, rows.map(([d, v]) => h("tr", {}, h("td", {}, d), h("td", { class: "num" }, share(v)))))))
      : h("p", { class: "muted" }, "No results yet."));
}
