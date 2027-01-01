import { h, icon } from "./dom.js";
import { nodeOf, current, ApiError, bytes, pct, fail, busy, badge, drawer, empty, check, meter, poll, toast } from "./lib.js";

// The systemd services of a server that the user picked, to look at. The gate reads them
// from the host's cgroup files and has no access to systemd, so there is nothing to press.

export function services(root) {
  // The server this page is about, even if the address changes while the picker is open.
  const server = nodeOf(current.id);
  let data = null, open = null;
  const choose = h("button", { type: "button", hidden: true, onclick: () => picker() }, icon("edit"), "Choose services");
  const status = h("div", { class: "muted" }, "Reading the server's services…");
  const body = h("tbody", {});
  const card = h("div", { class: "card", hidden: true },
    h("div", { class: "table-wrap" }, h("table", { class: "compare" },
      h("thead", {}, h("tr", {}, h("th", {}, "Service"), h("th", {}, "State"), h("th", { class: "num" }, "CPU"),
        h("th", { class: "bar" }, "Memory"), h("th", { class: "num" }, "Limit"))), body)),
    h("p", { class: "muted small mem-note" }, "CPU is a share of the whole server. Memory counts files a service has read recently, as on the Containers page, so it is usually higher than on the Memory page. Containers a service starts in Docker are not part of its figures."),
    h("p", { class: "muted small mem-note" }, "Running means it has processes now. The gate cannot control services: it only reads what the kernel counts for them."));
  const none = h("div", { class: "card", hidden: true }, empty("No services chosen", "Pick the ones you care about, such as your own apps. PM2 apps are not here: the Memory page lists them.",
    h("button", { class: "primary", type: "button", onclick: () => picker() }, "Choose services")));

  root.append(h("div", { class: "page" },
    h("div", { class: "page-head" }, h("h1", {}, "Services"), h("span", { class: "spacer" }), choose), status, card, none));

  async function load() {
    let r;
    try {
      r = await server.get("/services");
    } catch (e) {
      if (data) throw e; // keep showing the last reading
      status.hidden = false;
      if (e instanceof ApiError && e.status === 404) {
        status.replaceChildren(empty("This server cannot list its services yet", "Its agent is older than this panel. Update the agent, then come back."));
        return;
      }
      status.textContent = e.message;
      throw e;
    }
    data = r;
    render();
  }

  function row(s) {
    const state = s.running ? badge("good", "Running") : badge("idle", s.installed ? "Not running" : "Not installed");
    const full = s.limit && s.mem != null ? (s.mem / s.limit) * 100 : null;
    return h("tr", { class: s.running ? null : "off" },
      h("td", {}, h("div", { class: "cell-main" }, h("span", {}, s.name))),
      h("td", {}, state),
      h("td", { class: "num" }, s.cpu != null ? pct(s.cpu) : "–"),
      h("td", { class: "bar" }, s.mem != null
        ? [h("div", { class: "bar-val" }, h("span", {}, bytes(s.mem)), full != null ? h("span", {}, `${pct(full)} of limit`) : null),
          full != null ? meter(full, 80, 95) : null,
          s.swap ? h("div", { class: "cell-sub" }, `${bytes(s.swap)} in swap`) : null]
        : "–"),
      h("td", { class: "num" }, s.limit ? bytes(s.limit) : s.running ? "None" : "–"));
  }

  function render() {
    const byName = new Map(data.services.map(s => [s.name, s]));
    const rows = data.shown.map(n => byName.get(n)).filter(Boolean);
    status.hidden = !data.problem;
    status.textContent = data.problem || "";
    choose.hidden = !!data.problem;
    card.hidden = !!data.problem || !rows.length;
    none.hidden = !!data.problem || rows.length > 0;
    body.replaceChildren(...rows.map(row));
  }

  // Running ones first, the largest of them on top.
  function picker() {
    if (!data) return;
    const picked = new Set(data.shown);
    const all = [...data.services].sort((a, b) => b.running - a.running || (b.mem || 0) - (a.mem || 0) || a.name.localeCompare(b.name));
    const search = h("input", { type: "search", placeholder: "Filter by name", "aria-label": "Filter services" });
    const list = h("div", { class: "pick-list" });
    const count = h("span", { class: "muted small", role: "status" });
    const counted = () => { count.textContent = `${picked.size} chosen`; };
    const items = all.map(s => {
      const box = h("input", { type: "checkbox", checked: picked.has(s.name), onchange: () => { box.checked ? picked.add(s.name) : picked.delete(s.name); counted(); } });
      const hint = s.running ? (s.mem != null ? `Running · ${bytes(s.mem)}` : "Running") : s.installed ? "Not running" : "Not installed";
      return [s.name.toLowerCase(), check(s.name, box, hint)];
    });
    const filter = () => {
      const q = search.value.trim().toLowerCase();
      const found = items.filter(([name]) => name.includes(q)).map(([, el]) => el);
      list.replaceChildren(...(found.length ? found : [empty("No services match", null)]));
    };
    search.addEventListener("input", filter);
    // Enter in the filter must not save and close the picker.
    search.addEventListener("keydown", e => { if (e.key === "Enter") e.preventDefault(); });
    const save = h("button", { class: "primary", type: "submit" }, "Save");
    const err = h("div", { class: "error-text", role: "alert" });
    // The list can be long: the filter and Save stay on screen.
    const form = h("form", { class: "form pick" }, h("div", { class: "pick-head" }, search), list,
      h("div", { class: "pick-foot" }, err, h("div", { class: "form-actions" }, count, h("span", { class: "spacer" }), save)));
    const d = drawer("Choose services", form);
    open = d;
    d.onClose(() => { open = null; });
    form.addEventListener("submit", e => {
      e.preventDefault();
      err.textContent = "";
      busy(save, async () => {
        try {
          await server.put("/services", { shown: [...picked] });
        } catch (ex) { err.textContent = ex.message; return; }
        d.close();
        toast("Saved");
        await load().catch(fail);
      });
    });
    counted();
    filter();
    search.focus();
  }

  const stop = poll(load, 15000);
  return () => { stop(); open?.close(); };
}
