import { h, icon } from "./dom.js";
import { node, ApiError, bytes, pct, fail, busy, empty, meter, poll } from "./lib.js";

// Where a server's memory is: split by kind, then by container and program.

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

const KIND = { container: "Container", service: "Service", session: "SSH and console logins", program: "Program" };

export function memory(root) {
  let data = null, first = true;
  const open = new Set(); // groups whose processes are shown, kept across refreshes
  const refreshBtn = h("button", { type: "button", onclick: e => busy(e.currentTarget, () => load().catch(fail)) }, icon("restart"), "Refresh");
  const status = h("div", { class: "muted" }, "Reading the server's memory…");
  const swapNote = h("div", {});
  const split = h("div", {});
  const body = h("tbody", {});
  const content = h("div", { class: "mem-content", hidden: true }, swapNote,
    h("div", { class: "card" }, split),
    h("div", { class: "card" }, h("div", { class: "card-head" }, h("h2", {}, "What is using it"), h("span", { class: "sub" }, "By container and service, largest first, swap included")),
      h("div", { class: "table-wrap" }, h("table", { class: "compare" },
        h("thead", {}, h("tr", {}, h("th", {}, "Name"), h("th", { class: "bar" }, "Memory and swap"), h("th", { class: "num" }, "In memory"), h("th", { class: "num" }, "In swap"))), body)),
      h("p", { class: "muted small mem-note" }, "Counts what each program holds for itself. The Containers page also counts files a container has read recently, so its numbers are usually higher. ",
        "Several processes with the same name? ", h("code", {}, "sudo readlink /proc/<PID>/cwd"), " on the server shows the folder each one runs from.")));

  root.append(h("div", { class: "page" },
    h("div", { class: "page-head" }, h("h1", {}, "Memory"), h("span", { class: "spacer" }), refreshBtn), status, content));

  async function load() {
    try {
      data = await node.get("/metrics/memory");
    } catch (e) {
      if (data) throw e; // keep showing the last reading
      if (e instanceof ApiError && e.status === 404) {
        status.replaceChildren(empty("This server cannot show its memory yet", "Update its agent from the Servers page, then come back."));
        return;
      }
      status.textContent = e.message;
      throw e;
    }
    status.hidden = true;
    content.hidden = false;
    if (first && data.groups.length) open.add(key(data.groups[0]));
    first = false;
    render();
  }

  const key = g => g.kind + "/" + g.name;

  function render() {
    const d = data, share = v => d.total ? (v / d.total) * 100 : 0;
    const swapPct = d.swapTotal ? (d.swapUsed / d.swapTotal) * 100 : 0;
    swapNote.hidden = swapPct < 80;
    swapNote.replaceChildren(swapPct < 80 ? "" : h("div", { class: "callout warning" }, h("h3", {}, `Swap is ${pct(swapPct)} full`),
      h("p", {}, "The server moved memory to disk to make room, and has little room left to move more. If memory fills up too, Linux stops a program to free some. The In swap column shows whose memory was moved.")));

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

    const max = Math.max(0, ...d.groups.map(g => g.mem + g.swap));
    const cells = (mem, swap) => [
      h("td", { class: "bar" }, h("div", { class: "bar-val" }, h("span", {}, bytes(mem + swap))), meter(max ? ((mem + swap) / max) * 100 : 0, 101, 101)),
      h("td", { class: "num" }, bytes(mem)),
      h("td", { class: "num" }, swap ? bytes(swap) : "–")];
    const focused = body.contains(document.activeElement) ? document.activeElement.dataset.key : null;
    body.replaceChildren(...(d.groups.length ? d.groups.flatMap(g => {
      const k = key(g), isOpen = open.has(k);
      const toggle = h("button", { class: "ghost sm mem-toggle", type: "button", "data-key": k, "aria-expanded": String(isOpen), "aria-label": `Processes of ${g.name}`,
        onclick: () => { isOpen ? open.delete(k) : open.add(k); render(); } }, `${g.count} process${g.count > 1 ? "es" : ""}`, h("span", { "aria-hidden": "true" }, isOpen ? "▾" : "▸"));
      const rows = [h("tr", {}, h("td", {}, h("div", { class: "cell-main" }, g.name, " ", toggle), h("div", { class: "cell-sub" }, KIND[g.kind] || g.kind)), cells(g.mem, g.swap))];
      if (!isOpen) return rows;
      const sub = (title, note, mem, swap) => h("tr", { class: "sub-row" }, h("td", {}, h("div", { class: "cell-main" }, title), note ? h("div", { class: "cell-sub" }, note) : null), cells(mem, swap));
      for (const p of g.procs) rows.push(sub(h("span", { class: "mono mem-cmd" }, p.cmd || p.name), `PID ${p.pid}`, p.mem, p.swap));
      if (g.shared) rows.push(sub("Shared between its processes", "Counted once", g.shared, 0));
      const rest = g.count - g.procs.length;
      if (rest > 0) {
        const sum = f => g.procs.reduce((n, p) => n + p[f], 0);
        rows.push(sub(`${rest} smaller process${rest > 1 ? "es" : ""}`, null, Math.max(0, g.mem - g.shared - sum("mem")), Math.max(0, g.swap - sum("swap"))));
      }
      return rows;
    }) : [h("tr", {}, h("td", { colspan: "4" }, empty("No processes found", "The gate reads them from the host's /proc.")))]));
    if (focused) [...body.querySelectorAll("button")].find(b => b.dataset.key === focused)?.focus();
  }

  return poll(load, 30000);
}
