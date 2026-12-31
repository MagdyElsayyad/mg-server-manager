import { h, icon } from "./dom.js";
import { api, ApiError, bytes, busy, badge, empty } from "./lib.js";

// ---- Activity: who did what in the panel, and when -----------------------------------

const PAGE = 100;

function result(e) {
  if (!e.status) return badge("idle", "No answer");
  if (e.ok) return badge("good", "Done");
  // Some answers are a 200 that tells of a failure.
  return [badge("critical", "Failed"), e.status >= 400 ? h("div", { class: "cell-sub" }, `HTTP ${e.status}`) : null];
}

export function activity(root) {
  let list = [], more = false, oldest = 0, servers = [], filterKey = "";
  const seen = new Map(); // servers named in the log, which may be gone by now
  const search = h("input", { type: "search", placeholder: "Filter by action, user or IP", "aria-label": "Filter the activity log", maxlength: "100", oninput: () => { clearTimeout(typing); typing = setTimeout(reload, 300); } });
  search.style.width = "240px";
  const pick = h("select", { "aria-label": "Server", onchange: () => reload() }, h("option", { value: "" }, "All servers"));
  pick.style.width = "auto";
  const refresh = h("button", { type: "button", onclick: e => busy(e.currentTarget, reload) }, icon("restart"), "Refresh");
  const problem = h("div", { class: "callout critical", role: "alert", hidden: true });
  const body = h("tbody", {});
  const table = h("div", { class: "card table-wrap", hidden: true }, h("table", { class: "activity" },
    h("thead", {}, h("tr", {}, ["When", "What", "Result", "Who", "Server", "IP"].map(t => h("th", { scope: "col" }, t)))), body));
  const note = h("div", { role: "status" }, h("p", { class: "muted" }, "Loading the activity log…"));
  const err = h("div", { class: "error-text", role: "alert", hidden: true });
  // A disabled button loses the keyboard focus: give it back, unless the filter has it by now.
  const refocus = () => { if (document.activeElement === document.body) moreBtn.focus(); };
  const moreBtn = h("button", { type: "button", onclick: e => busy(e.currentTarget, () => load(oldest)).then(refocus) }, "Load more");
  const foot = h("div", { class: "row", hidden: true }, moreBtn);
  const kept = h("p", { class: "muted small" });
  root.append(h("div", { class: "page" },
    h("div", { class: "page-head" }, h("h1", {}, "Activity"), h("span", { class: "sub" }, "Who did what in the panel"),
      h("span", { class: "spacer" }), search, pick, refresh),
    problem, err, table, note, foot, kept));

  // Rebuilt only when it changes, so an open dropdown stays open.
  function renderPick() {
    const opts = servers.map(s => [s.id, s.name]);
    for (const [id, name] of seen) if (servers.length && !servers.some(s => s.id === id)) opts.push([id, `${name} (removed)`]);
    const key = JSON.stringify(opts);
    if (key === filterKey) return;
    filterKey = key;
    const value = pick.value;
    pick.replaceChildren(h("option", { value: "" }, "All servers"), ...opts.map(([id, name]) => h("option", { value: id }, name)));
    pick.value = opts.some(([id]) => id === value) ? value : "";
  }

  function row(e) {
    return h("tr", {},
      h("td", {}, new Date(e.t).toLocaleString()),
      h("td", {}, h("div", { class: "cell-main" }, e.action),
        e.again ? h("div", { class: "cell-sub" }, `${e.again} more time${e.again > 1 ? "s" : ""}`) : null),
      h("td", {}, result(e)),
      h("td", {}, e.user || "–"),
      h("td", {}, e.serverName || e.server || "–"),
      h("td", { class: "mono" }, e.ip || "–"));
  }

  function render() {
    renderPick();
    body.replaceChildren(...list.map(row));
    table.hidden = !list.length;
    note.hidden = !!list.length;
    foot.hidden = !more;
    if (!list.length) {
      note.replaceChildren(h("div", { class: "card" }, search.value.trim() || pick.value
        ? empty("Nothing matches", "Change the filter.")
        : empty("Nothing yet", "Sign-ins and every change made in the panel are listed here.")));
    }
  }

  let typing = null, run = 0;

  async function load(before) {
    const mine = ++run;
    err.hidden = true;
    const q = new URLSearchParams({ limit: String(PAGE), server: pick.value, q: search.value.trim() });
    if (before) q.set("before", String(before));
    try {
      const r = await api.get(`/api/activity?${q}`);
      if (mine !== run) return; // the filter changed while this was loading
      list = before ? list.concat(r.entries) : r.entries;
      more = r.more;
      oldest = r.entries.at(-1)?.id;
      // A line that counts repeats is written after them, with the time of the last one.
      list.sort((a, b) => Date.parse(b.t) - Date.parse(a.t));
      for (const e of r.entries) if (e.server && e.server !== "local" && !seen.has(e.server)) seen.set(e.server, e.serverName || e.server);
      problem.hidden = !r.problem;
      problem.textContent = r.problem ? `The newest actions could not be saved to this log: ${r.problem}` : "";
      kept.textContent = `The core keeps the newest ${bytes(r.maxBytes / 2)} to ${bytes(r.maxBytes)} of this log, about 10,000 actions or more, and deletes what is older. It holds names, never passwords, keys, .env contents or commands. Deploys the gate starts itself, after checking a branch, are in the app's own list.`;
      render();
    } catch (e) {
      if (mine !== run) return;
      if (!list.length) note.replaceChildren();
      if (e instanceof ApiError && e.status === 401) return; // the sign-in form is shown
      err.textContent = "Could not load the log: " + (e instanceof ApiError ? e.message : "the gate is not responding. Try again in a moment.");
      err.hidden = false;
      // Next to the button that was used, which can be a hundred rows from the top.
      if (before) foot.append(err); else table.before(err);
    }
  }
  const reload = () => { clearTimeout(typing); return load(); };

  reload();
  api.get("/api/servers").then(r => { servers = r.servers; if (list.length) render(); else renderPick(); }).catch(() => {});
  return () => { run++; clearTimeout(typing); };
}
