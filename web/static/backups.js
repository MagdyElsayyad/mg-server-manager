import { h, icon } from "./dom.js";
import { node, current, ApiError, bytes, ago, duration, toast, fail, busy, badge, check, confirmDialog, drawer, empty, field, poll } from "./lib.js";
import { showLogs } from "./pages.js";
import { codeField } from "./twofactor.js";

// Daily backups of a server's database containers, and restore tests that prove them.

const ENGINE = { postgres: "PostgreSQL", mysql: "MySQL or MariaDB" };
const KIND = { backup: "Backup", "restore-test": "Restore test" };

const path = (name, action) => `/db-backups/databases/${encodeURIComponent(name)}${action ? "/" + action : ""}`;
const when = iso => new Date(iso).toLocaleString();
const took = r => { const s = (Date.parse(r.finished) - Date.parse(r.started)) / 1000; return s < 60 ? `${Math.max(1, Math.round(s))} s` : duration(s); };
const where = s => s.kind === "s3" ? `${s.endpoint}/${s.bucket}${s.prefix ? "/" + s.prefix : ""}` : s.dir;

function errorBox() { return h("div", { class: "error-text", role: "alert" }); }

function code(text) {
  const copy = h("button", { class: "sm", type: "button", onclick: async () => {
    try { await navigator.clipboard.writeText(text); copy.textContent = "Copied"; }
    catch { copy.textContent = "Select and copy by hand"; }
    setTimeout(() => copy.replaceChildren(icon("copy"), "Copy"), 2500);
  } }, icon("copy"), "Copy");
  return h("div", { class: "code-block" }, h("pre", { class: "out" }, text), copy);
}

// The password that opens the backups, with why it has to leave this server.
function showPassword(password) {
  drawer("Backup password",
    h("div", { class: "callout critical" }, h("h3", {}, "Keep this password outside this server"),
      h("p", {}, "Every backup is encrypted with it. If this server is lost and the password with it, no backup can be opened by anyone. Put it in your password manager now.")),
    code(password),
    h("p", { class: "muted small" }, "You can see it again here as long as this server works."));
}

// The admin's password again, and the code with two-factor on: the backup password opens
// every dump, so a session alone does not show it.
function askPassword() {
  const pw = h("input", { type: "password", autocomplete: "current-password", required: true });
  const code = codeField();
  const err = errorBox();
  const btn = h("button", { class: "primary", type: "submit" }, icon("key"), "Show password");
  const form = h("form", { class: "form" },
    field("Your password", pw, "The admin password, asked again because the backup password opens every backup"),
    code.el, err, h("div", { class: "row" }, btn));
  const d = drawer("Show backup password", form);
  form.addEventListener("submit", e => {
    e.preventDefault();
    err.textContent = "";
    busy(btn, async () => {
      try {
        const r = await node.post("/db-backups/password", { password: pw.value, code: code.value });
        d.close();
        showPassword(r.password);
      } catch (ex) {
        if (ex instanceof ApiError && ex.status === 401) throw ex;
        err.textContent = ex.message;
        if (!code.asked(ex) && ex.status === 403) { pw.focus(); pw.select(); }
      }
    });
  });
  pw.focus();
}

export function backups(root) {
  let data = null, shown = "", turn = 0;
  const status = h("div", { class: "muted" }, "Looking for databases…");
  const notes = h("div", { class: "stack" });
  const jobBox = h("div", { role: "status" });
  const body = h("tbody", {});
  const summary = h("span", { class: "sub" });
  const setBtn = h("button", { type: "button", disabled: true, onclick: () => settings() }, icon("settings"), "Settings");
  const pwBtn = h("button", { type: "button", hidden: true, onclick: askPassword }, icon("key"), "Show password");
  const content = h("div", { class: "stack", hidden: true }, notes, jobBox,
    h("div", { class: "card" }, h("div", { class: "card-head" }, h("h2", {}, "Databases"), summary),
      h("div", { class: "table-wrap" }, h("table", { class: "compare" },
        h("thead", {}, h("tr", {}, ["Container", "Daily backup", "Last backup", "Last restore test"].map(t => h("th", {}, t)), h("th", {}, h("span", { hidden: true }, "Actions")))), body))),
    h("p", { class: "muted small" }, "PostgreSQL, MySQL and MariaDB containers are found by their image. A backup is a dump of everything in the container's database server, its users included. A restore test loads the newest backup into a throw-away database, counts the tables and removes it: your real database is not touched."));

  summary.style.overflowWrap = "anywhere"; // a long path or address
  content.style.gridTemplateColumns = "minmax(0, 1fr)"; // a wide table scrolls by itself, not the page
  root.append(h("div", { class: "page" },
    h("div", { class: "page-head" }, h("h1", {}, "Backups"), h("span", { class: "spacer" }), pwBtn, setBtn), status, content));

  async function load() {
    try {
      data = await node.get("/db-backups");
    } catch (e) {
      if (e instanceof ApiError && e.status === 404) {
        status.hidden = false;
        status.replaceChildren(empty("This server cannot back up databases yet", "Update its agent from the Servers page, then come back."));
        return;
      }
      if (e instanceof ApiError && e.status === 401) throw e;
      status.hidden = false;
      status.textContent = e.message;
      return;
    }
    status.hidden = true;
    content.hidden = false;
    setBtn.disabled = false;
    const now = JSON.stringify(data) + Math.floor(Date.now() / 60000);
    if (now === shown) return; // a redraw would take the keyboard focus for nothing
    shown = now;
    render();
  }

  function render() {
    const s = data.settings, ready = !!s.kind;
    pwBtn.hidden = !ready;
    summary.textContent = ready ? `Every day at ${s.at} (${data.zone}) to ${where(s)}` : "";
    notes.replaceChildren(...[
      ready ? null : h("div", { class: "callout" }, h("h3", {}, "Choose where the backups go"),
        h("p", {}, "A folder on this server, or S3 storage somewhere else. Then switch on the databases to back up."),
        h("button", { class: "primary", type: "button", onclick: () => settings() }, "Set up backups")),
      data.sameDisk ? h("div", { class: "callout warning" }, h("h3", {}, "These backups are on the same disk as the databases"),
        h("p", {}, "They help when data is deleted by mistake, not when the disk or the server is lost. Use S3 storage or a folder on another disk to be safe from that too.")) : null,
      ready && current.id !== "local" ? h("div", { class: "callout" }, h("p", {}, "A failed or late backup on this server shows only here: it is not sent as an alert. The core's own server does send alerts.")) : null,
    ].filter(Boolean));
    const j = data.job;
    jobBox.replaceChildren(...(j ? [h("div", { class: "callout" }, h("div", { class: "row" },
      h("span", {}, `${KIND[j.kind]} of ${j.name} is running, started ${ago(j.started)}.`), h("span", { class: "spacer" }),
      j.hasLog ? h("button", { class: "sm", type: "button", "data-key": "log", onclick: () => showLogs("/db-backups/job/logs", `${KIND[j.kind]} of ${j.name}`) }, icon("logs"), "Follow log") : null))] : []));
    const focus = document.activeElement?.getAttribute?.("data-key");
    body.replaceChildren(...(data.databases.length ? data.databases.map(row)
      : [h("tr", {}, h("td", { colspan: "5" }, empty("No database containers found", "PostgreSQL, MySQL and MariaDB containers on this server show up here.")))]));
    if (focus) [...content.querySelectorAll("[data-key]")].find(x => x.getAttribute("data-key") === focus)?.focus();
  }

  function row(d) {
    const s = data.settings, ready = !!s.kind, b = d.last, t = d.lastTest;
    const act = (key, label, on, title, fn, ic) => h("button", { class: "sm", type: "button", disabled: !on, title, "data-key": `${key} ${d.name}`,
      onclick: e => busy(e.currentTarget, fn) }, ic ? icon(ic) : null, label);
    const free = ready && !data.job;
    const why = !ready ? "Set up backups first" : data.job ? "Another job is running" : null;
    const result = (r, good, verb) => !r ? h("span", { class: "muted" }, "Never") : h("div", {},
      r.state === "failed" ? [badge("critical", "Failed"), h("div", { class: "cell-sub" }, r.message),
        good ? h("div", { class: "cell-sub" }, `Last good one: ${ago(good.finished)}`) : h("div", { class: "cell-sub" }, "None has worked yet")]
        : r.state === "running" ? [badge("warning", "Running"), good ? h("div", { class: "cell-sub" }, `Last good one: ${ago(good.finished)}`) : null]
          : [badge(r.warning ? "warning" : "good", ago(r.finished)), h("div", { class: "cell-sub", title: when(r.finished) }, verb(r)),
            r.warning ? h("div", { class: "cell-sub" }, r.warning) : null]);
    const late = d.alert && b?.state !== "failed" ? h("div", { class: "cell-sub" }, badge("critical", "Late"), " ", d.alert) : null;
    const cell = (...content) => { const td = h("td", {}, content); td.style.minWidth = "150px"; return td; }; // readable on a phone
    return h("tr", {},
      cell(h("div", { class: "cell-main" }, d.name, " ", d.found ? d.running ? null : badge("warning", "Stopped") : badge("idle", "Container gone")),
        h("div", { class: "cell-sub" }, [ENGINE[d.engine], d.image].filter(Boolean).join(" · "))),
      h("td", {}, toggle(d, ready), d.on ? h("div", { class: "cell-sub" }, `Next: ${when(d.next)} your time`) : null),
      cell(result(b, d.good, r => `${bytes(r.size)} dump in ${took(r)}, added ${bytes(r.added)}`), late,
        d.good && !d.here && ready ? h("div", { class: "cell-sub" }, "The last good backup is at an earlier destination.") : null),
      cell(result(t, d.tested, r => `${r.tables} tables came back`)),
      h("td", {}, h("div", { class: "actions" },
        act("backup", "Back up now", free && d.running, why || (d.running ? null : "The container is not running"), () => start(d, "backup")),
        act("test", "Test restore", free && d.here, why || (d.here ? null : "Back it up first"), () => start(d, "restore-test")),
        act("history", "History", true, null, () => history(d), "logs"))));
  }

  function toggle(d, ready) {
    const btn = h("button", { type: "button", class: "switch", role: "switch", "aria-checked": String(d.on), "aria-label": `Daily backup of ${d.name}`,
      disabled: !ready && !d.on, title: ready ? null : "Set up backups first", "data-key": `on ${d.name}` },
    h("span", { class: "switch-track", "aria-hidden": "true" }, h("span", { class: "switch-thumb" })), h("span", {}, d.on ? d.at || data.settings.at : "Off"));
    btn.onclick = () => busy(btn, async () => {
      if (d.on && !await confirmDialog({ title: `Stop backing up ${d.name}?`, body: "The backups made so far stay at the destination.", confirm: "Stop backups" })) return;
      try {
        await node.put(path(d.name), { on: !d.on, at: "" });
        toast(d.on ? `${d.name} is no longer backed up daily` : `${d.name} is backed up every day from now on`);
      } catch (e) { fail(e); }
      await load();
    });
    return btn;
  }

  async function start(d, kind) {
    try { await node.post(path(d.name, kind)); toast(`${KIND[kind]} of ${d.name} started`); } catch (e) { fail(e); }
    await load();
  }

  async function history(d) {
    const box = h("div", { class: "stack" }, h("div", { class: "muted" }, "Loading…"));
    const parts = [];
    if (d.on) {
      const at = h("input", { type: "time", value: d.at || data.settings.at, required: true });
      const err = errorBox();
      const save = h("button", { type: "submit" }, "Save time");
      const set = (v, btn) => busy(btn, async () => {
        err.textContent = "";
        try { await node.put(path(d.name), { on: true, at: v }); toast("Time saved"); dr.close(); load(); } catch (e) { err.textContent = e.message; }
      });
      parts.push(h("form", { class: "form", onsubmit: e => { e.preventDefault(); set(at.value, save); } },
        field("Back up every day at", at, data.zone), err,
        h("div", { class: "form-actions" }, d.at ? h("button", { type: "button", onclick: e => set("", e.currentTarget) }, `Use the server's time (${data.settings.at})`) : null, save)));
    }
    const dr = drawer(d.name, parts, box);
    let r;
    try { r = await node.get(path(d.name)); } catch (e) { box.replaceChildren(h("div", { class: "error-text", role: "alert" }, e.message)); return; }
    const runs = r.runs.map(x => h("details", {},
      h("summary", {}, badge(x.state === "ok" ? "good" : x.state === "running" ? "warning" : "critical", x.state === "ok" ? "OK" : x.state === "running" ? "Running" : "Failed"),
        ` ${KIND[x.kind]} · ${when(x.started)}`, x.state === "running" ? null : ` · ${took(x)}`),
      h("div", { class: "stack" },
        h("div", { class: "small" }, [x.trigger === "manual" ? `Started by ${x.user || "hand"}` : "Scheduled", x.size ? `${bytes(x.size)} dump` : null, x.tables ? `${x.tables} tables` : null, x.snapshot ? `snapshot ${x.snapshot.slice(0, 8)}` : null].filter(Boolean).join(" · ")),
        x.message ? h("div", { class: "error-text" }, x.message) : null,
        x.warning ? h("div", { class: "small" }, "Warning: " + x.warning) : null,
        x.log ? h("pre", { class: "out", tabindex: "0", "aria-label": "Log" }, x.log) : h("div", { class: "muted small" }, x.state === "running" ? "The log shows here when it ends." : "The log is not kept."))));
    box.replaceChildren(...[
      h("h3", {}, "History"),
      runs.length ? runs : empty("Nothing yet", "Back it up to see its runs here."),
      r.restore.length ? h("details", {}, h("summary", {}, "Restore by hand"),
        h("div", { class: "stack" },
          h("div", { class: "callout warning" }, h("p", {}, "The gate never restores over a running database. These commands load a backup into a new one, so you can look at it first and then switch your app over.")),
          r.restore.map((x, i) => h("div", { class: "stack" }, h("div", {}, `${i + 1}. ${x.text}`), code(x.command))))) : null].flat().filter(Boolean));
  }

  function settings() {
    const s = data.settings, first = !s.kind;
    const text = (value, placeholder, attrs) => h("input", { type: "text", value: value || "", placeholder, autocomplete: "off", spellcheck: "false", ...attrs });
    const kind = h("select", {}, h("option", { value: "folder" }, "A folder on this server"), h("option", { value: "s3" }, "S3-compatible storage"));
    kind.value = s.kind || "folder";
    const f = {
      dir: text(s.dir, "/var/backups/databases"),
      endpoint: text(s.endpoint, "https://s3.eu-central-1.amazonaws.com", { inputmode: "url" }), bucket: text(s.bucket, "my-backups"),
      prefix: text(s.prefix, "server-1/databases"), region: text(s.region, "eu-central-1"), keyId: text(s.keyId),
      at: h("input", { type: "time", value: s.at, required: true }),
      keepDaily: h("input", { type: "number", min: "1", max: "366", value: String(s.keepDaily), required: true }),
      keepWeekly: h("input", { type: "number", min: "0", max: "520", value: String(s.keepWeekly), required: true }),
    };
    const secret = h("input", { type: "password", autocomplete: "new-password", placeholder: s.hasSecret ? "Saved. Type to replace" : "" });
    const password = h("input", { type: "password", autocomplete: "new-password", placeholder: first ? "Empty: a new one is made" : "Saved. Type to replace" });
    const weekly = h("input", { type: "checkbox", checked: s.testWeekly });
    const startNew = h("input", { type: "checkbox" });
    const folderBox = h("div", { class: "form" }, field("Folder", f.dir, "made when it is missing"),
      h("p", { class: "muted small" }, "On the same disk as the databases it does not protect against losing that disk. If the folder is on a disk of its own, mount that disk before the first backup."));
    const s3Box = h("div", { class: "form" }, field("Endpoint", f.endpoint, "without the bucket"),
      h("div", { class: "grid grid-2" }, field("Bucket", f.bucket), field("Folder in the bucket", f.prefix, "one per server")),
      field("Region", f.region, "if your provider has one"),
      h("div", { class: "grid grid-2" }, field("Access key ID", f.keyId), field("Secret key", secret)),
      h("p", { class: "muted small" }, "The key needs to read, write, list and delete in this bucket. Turn on versioning or object lock at the provider, so backups survive if somebody takes over this server."));
    const swap = () => { folderBox.hidden = kind.value !== "folder"; s3Box.hidden = kind.value !== "s3"; };
    kind.addEventListener("change", swap);
    swap();
    const err = errorBox();
    const save = h("button", { class: "primary", type: "submit" }, "Save");
    const form = h("form", { class: "form", novalidate: true },
      h("fieldset", {}, h("legend", {}, "Where"), field("Back up to", kind), folderBox, s3Box,
        first ? null : check("Start a new repository", startNew, "Only when the backups at this destination were deleted. A disk that is not mounted looks the same: mount it instead.")),
      h("fieldset", {}, h("legend", {}, "When"), field("Every day at", f.at, data.zone),
        h("div", { class: "grid grid-2" }, field("Daily backups to keep", f.keepDaily), field("Weekly backups to keep", f.keepWeekly)),
        h("p", { class: "muted small" }, "Every backup of the last two days is kept as well. After that only the newest of each day stays."),
        check("Test a restore of each database once a week", weekly, "Right after its daily backup. It needs free disk space for a second copy while it runs.")),
      h("details", {}, h("summary", {}, "Backup password"),
        h("div", { class: "form" }, h("p", { class: "muted small" }, "Leave this empty unless the destination already holds backups made with a password you know, for example after reinstalling the gate. For a destination the gate has used before, it still knows the password."),
          field("Password", password))),
      err, h("div", { class: "form-actions" }, h("button", { type: "button", onclick: () => dr.close() }, "Cancel"), save));
    const dr = drawer("Backup settings", form);
    form.addEventListener("submit", e => {
      e.preventDefault();
      err.textContent = "";
      const out = { kind: kind.value, secret: secret.value, password: password.value, testWeekly: weekly.checked, startNew: startNew.checked };
      for (const [k, el] of Object.entries(f)) out[k] = el.type === "number" ? Number(el.value) : el.value.trim();
      busy(save, async () => {
        let r;
        try { r = await node.put("/db-backups/settings", out); } catch (ex) {
          err.textContent = ex.message;
          save.scrollIntoView({ block: "nearest" }); // the error is right above it
          return;
        }
        dr.close();
        toast("Backup settings saved");
        if (r.password) showPassword(r.password);
        load();
      });
    });
  }

  // Every 5 seconds while a job runs, else every 30.
  return poll(async () => { if (!data || data.job || turn % 6 === 0) await load(); turn++; }, 5000);
}
