import { h, icon } from "./dom.js";
import { api, ago, toast, fail, busy, confirmDialog, drawer, badge, empty, field, check, poll, streamInto } from "./lib.js";
import { rollsBack } from "./rollback.js";

// ---- Apps: git repositories the gate deploys to servers ----------------------------
//
// An app is one repository, one access and one name. It runs in one or more targets:
// a folder on a server, each with its own deploy command, .env and variables. A server
// can hold the same app in several folders, never two apps in one folder.

const DEFAULT_COMMAND = "docker compose up -d --build --remove-orphans";
const short = c => (c ? c.slice(0, 7) : "");
const slug = s => s.toLowerCase().replace(/[^a-z0-9]+/g, "-").replace(/^-+|-+$/g, "").slice(0, 40) || "app";
const appHref = id => `#/apps/${encodeURIComponent(id)}`;

// targetState is a target's deploy status: a badge kind and its words.
function targetState(t) {
  const l = t.last;
  if (t.missing) return ["critical", "Server removed"];
  if (!l) return t.deployed ? ["good", `Deployed ${short(t.deployed)}`] : ["idle", "Not deployed yet"];
  switch (l.state) {
    case "waiting": return ["warning", "Waiting its turn"];
    case "starting": return ["warning", "Starting…"];
    case "running": return ["warning", `Deploying ${short(l.commit) || "…"}`];
    case "succeeded": return ["good", `Deployed ${short(l.commit)}`];
    case "canceled": return ["idle", "Canceled"];
    default: return ["critical", "Deploy failed"];
  }
}

function runBadge(t) { return badge(...targetState(t)); }

// repoName shortens a repository address to its owner/name.
function repoName(repo) {
  const m = /[/:]([^/:]+\/[^/]+?)(?:\.git)?\/?$/.exec(repo || "");
  return m ? m[1] : repo;
}

// liveCommit is the commit a target runs, as far as the gate knows.
const liveCommit = t => (t.last?.state === "succeeded" ? t.last.commit : t.deployed) || "";

// serverTag is one target on the apps list: its server's name and a status dot, with a
// short note only when it is not simply running the branch tip.
function serverTag(a, t) {
  const [kind, text] = targetState(t);
  const behind = kind === "good" && a.head && liveCommit(t) && liveCommit(t) !== a.head;
  const note = kind !== "good" ? text.replace(/ yet$/, "") : behind ? short(liveCommit(t)) : "";
  const tip = [label(a, t), t.dir, text, t.auto ? (a.autoDeploy ? "Deploys on every push" : "Deploys on push, but auto-deploy is off for the app") : "Deploys by hand",
    t.last?.state === "failed" ? t.last.message : ""].filter(Boolean).join("\n");
  return h("span", { class: `srv-tag ${kind}${behind ? " behind" : ""}`, title: tip },
    h("span", {}, label(a, t)),
    note ? h("span", { class: "srv-note" }, note) : null,
    t.auto ? null : h("span", { class: "srv-note" }, "manual"));
}

// autoSwitch is the app-wide auto-deploy switch. Off, no push or new commit deploys the
// app anywhere; each server keeps its own "deploy on every push", which applies again
// once it is back on. With no server set to deploy on push there is nothing to switch.
function autoSwitch(a, done) {
  const set = a.targets.filter(t => t.auto).length;
  const on = a.autoDeploy && set > 0;
  const title = !set ? (a.targets.length ? "No server deploys on push: turn it on for a server with Edit" : "Add a server first")
    : on ? `Pushes to ${a.branch} deploy to ${set} server${set > 1 ? "s" : ""}. Click to turn off.`
    : "Auto-deploy is off: pushes deploy nothing. Click to turn on.";
  const btn = h("button", { type: "button", class: "switch", role: "switch", "aria-checked": String(on), title,
    "aria-label": `Auto-deploy ${a.name}`, disabled: set ? null : true },
    h("span", { class: "switch-track", "aria-hidden": "true" }, h("span", { class: "switch-thumb" })),
    h("span", { class: "switch-text" }, on ? "Auto-deploy on" : "Auto-deploy off"));
  btn.onclick = () => busy(btn, async () => {
    const next = !a.autoDeploy;
    try {
      const r = await api.post(`/api/apps/${encodeURIComponent(a.id)}/auto`, { on: next });
      Object.assign(a, r);
      btn.setAttribute("aria-checked", String(next));
      btn.lastChild.textContent = next ? "Auto-deploy on" : "Auto-deploy off";
      toast(next ? `Auto-deploy on for ${a.name}` : `Auto-deploy off for ${a.name}: pushes deploy nothing`);
    } catch (e) { fail(e); }
    done?.();
  });
  return btn;
}

// targetsSummary sums up where an app's targets stand, in a few words.
function targetsSummary(a) {
  const n = a.targets.length;
  const kinds = a.targets.map(t => targetState(t)[0]);
  const count = k => kinds.filter(x => x === k).length;
  const onTip = a.targets.filter((t, i) => kinds[i] === "good" && a.head && liveCommit(t) === a.head).length;
  const parts = [`${n} server${n > 1 ? "s" : ""}`];
  if (onTip) parts.push(onTip === n ? `all on ${short(a.head)}` : `${onTip} on ${short(a.head)}`);
  if (count("warning")) parts.push(`${count("warning")} deploying`);
  if (count("critical")) parts.push(`${count("critical")} need attention`);
  return parts.join(" · ");
}

const waiting = t => t.last?.state === "waiting"; // behind the app's other copy on the same server
const running = t => t.last && (waiting(t) || t.last.state === "starting" || t.last.state === "running");
const triggerText = { manual: "by hand", webhook: "on push", poll: "new commit found", redeploy: "redeploy" };

// label names a target: its server, and its folder when the app has another target
// on the same server.
function label(a, t) {
  return a.targets.some(o => o.id !== t.id && o.server === t.server) ? `${t.name} · ${t.dir}` : t.name;
}

function hookURL(a) { return location.origin + a.webhookPath; }

// A webhook address GitHub can never reach: through an SSH tunnel or a private address.
function hookUnreachable() {
  const host = location.hostname;
  return location.protocol !== "https:" || /^(localhost|127\.|10\.|192\.168\.|172\.(1[6-9]|2\d|3[01])\.|\[?::1)/.test(host);
}

function copyButton(getText, text = "Copy") {
  const b = h("button", { class: "sm", type: "button" }, icon("copy"), text);
  b.addEventListener("click", async () => {
    try { await navigator.clipboard.writeText(getText()); toast("Copied"); }
    catch { toast("Your browser blocked copying: select the text and copy it by hand", "error"); }
  });
  return b;
}

export function apps(root, app, id) {
  return id ? appPage(root, app, id) : appList(root, app);
}

// ---- the apps on one server ----------------------------------------------------------

// serverApps is the card on a server's overview: every folder an app has there.
// Returns { el, destroy }.
export function serverApps(server) {
  const body = h("div", {}, h("p", { class: "muted" }, "Loading…"));
  const el = h("div", { class: "card" },
    h("div", { class: "card-head" }, h("h2", {}, "Apps"), h("span", { class: "sub small" }, "Deployed to this server"),
      h("span", { class: "spacer" }), h("a", { href: "#/apps" }, "All apps")),
    body);

  let lastSig = "", lastPaint = 0;
  async function load() {
    const r = await api.get("/api/apps");
    const list = r.apps.flatMap(a => a.targets.filter(t => t.server === server).map(t => [a, t]));
    const sig = JSON.stringify(list);
    if (sig !== lastSig || Date.now() - lastPaint > 60000) { lastSig = sig; lastPaint = Date.now(); render(list); }
  }

  function render(list) {
    if (!list.length) {
      body.replaceChildren(empty("No apps on this server", "Add this server to an app to deploy it here.", h("a", { href: "#/apps" }, "Open Apps")));
      return;
    }
    body.replaceChildren(h("div", { class: "table-wrap" }, h("table", {},
      h("thead", {}, h("tr", {}, h("th", {}, "App"), h("th", {}, "Folder"), h("th", {}, "Status"), h("th", {}, "Deploys"), h("th", {}, h("span", { hidden: true }, "Actions")))),
      h("tbody", {}, list.map(([a, t]) => h("tr", {},
        h("td", {}, h("a", { href: appHref(a.id), class: "cell-main", title: a.repo }, a.name),
          h("div", { class: "cell-sub mono" }, a.branch)),
        h("td", { class: "mono small" }, t.dir),
        h("td", {}, runBadge(t),
          t.at ? h("div", { class: "cell-sub" }, `Last success ${ago(Date.parse(t.at) / 1000)}`) : null,
          t.last?.state === "failed" ? h("div", { class: "error-text small" }, t.last.message || "the deploy failed") : null),
        h("td", { class: "small" }, !t.auto ? h("span", { class: "muted" }, "By hand") : a.autoDeploy ? "On every push" : h("span", { class: "muted" }, "Paused for the app")),
        h("td", {}, h("div", { class: "actions" },
          h("button", { class: "ghost sm", type: "button", disabled: running(t) ? true : null, "aria-label": `Deploy ${a.name} to ${t.dir}`,
            onclick: e => busy(e.currentTarget, () => deployAndWatch(a, t, load)) }, "Deploy")))))))));
  }

  return { el, destroy: poll(load, 5000) };
}

// ---- the list ------------------------------------------------------------------------

function appList(root, app) {
  const body = h("div", {});
  const add = () => editApp(null, app, a => { location.hash = appHref(a.id); });
  root.append(h("div", { class: "page" },
    h("div", { class: "page-head" }, h("h1", {}, "Apps"), h("span", { class: "sub" }, "Deploy from git to your servers"),
      h("span", { class: "spacer" }), h("button", { class: "primary", type: "button", onclick: add }, icon("plus"), "Add app")),
    body));

  let list = [], lastSig = "", lastPaint = 0;
  async function load() {
    const r = await api.get("/api/apps");
    list = r.apps;
    // Redrawn only on a change, or now and then for the "ago" times: see appPage.
    const sig = JSON.stringify(list);
    if (sig !== lastSig || Date.now() - lastPaint > 60000) { lastSig = sig; lastPaint = Date.now(); render(); }
  }

  function render() {
    if (!list.length) {
      body.replaceChildren(h("div", { class: "card" }, empty("No apps yet",
        "Add a repository with a docker-compose.yml or a deploy script. Then add the servers it runs on, each with its own folder, .env and deploy command. It deploys by hand or on every push to the branch.",
        h("button", { class: "primary", type: "button", onclick: add }, icon("plus"), "Add app"))));
      return;
    }
    const rows = list.map(a => {
      const auto = a.targets.filter(t => t.auto).length;
      const c = a.headCommit;
      const failing = a.targets.filter(t => t.last?.state === "failed");
      return h("tr", { class: "app-row" },
        h("td", { class: "app-cell" }, h("a", { href: appHref(a.id), class: "cell-main", title: a.repo }, a.name),
          c ? h("div", { class: "app-commit", title: c.subject }, c.subject) : null,
          h("div", { class: "cell-sub" }, h("span", { class: "mono" }, a.branch),
            a.head ? [" · ", h("span", { class: "mono" }, short(a.head))] : null,
            c?.author ? ` · ${c.author}` : "", c?.when ? ` · ${ago(c.when)}` : ""),
          h("div", { class: "cell-sub mono repo" }, repoName(a.repo))),
        h("td", {}, a.targets.length ? h("div", { class: "stack tight" },
          h("div", { class: "cell-sub" }, targetsSummary(a)),
          h("div", { class: "srv-tags" }, a.targets.map(t => serverTag(a, t))),
          failing.length ? h("div", { class: "error-text small" },
            `${label(a, failing[0])}: ${failing[0].last.message || "the deploy failed"}`, failing.length > 1 ? ` (and ${failing.length - 1} more)` : "") : null)
          : h("a", { href: appHref(a.id), class: "muted" }, "No servers yet: add one")),
        h("td", {}, h("div", { class: "stack small" }, autoSwitch(a, load),
          auto ? h("div", { class: a.autoDeploy ? "" : "muted" }, a.autoDeploy ? "" : "Paused: ", "webhook on push",
            a.poll ? `, polling every ${a.pollMinutes} min` : "") : h("span", { class: "muted" }, "By hand only"),
          auto && a.pollError ? h("div", { class: "error-text" }, a.pollError) : null)),
        h("td", {}, h("div", { class: "actions" },
          h("button", { class: "ghost sm", type: "button", disabled: a.targets.length ? null : true, "aria-label": `Deploy ${a.name} to all its servers`,
            onclick: e => busy(e.currentTarget, () => deployNow(a, null, load)) }, "Deploy"),
          h("button", { class: "ghost sm", type: "button", onclick: () => { location.hash = appHref(a.id); } }, "Open"))));
    });
    body.replaceChildren(h("div", { class: "card table-wrap" }, h("table", {},
      h("thead", {}, h("tr", {}, h("th", {}, "App"), h("th", {}, "Servers"), h("th", {}, "Deploys automatically"), h("th", {}, h("span", { hidden: true }, "Actions")))),
      h("tbody", {}, rows))));
  }

  return poll(load, 5000);
}

// deployNow deploys a to targets (all of them when targets is null).
// back makes it a roll back: the dialog says what that does not bring back.
async function deployNow(a, targets, done, commit, back = false) {
  const list = targets || a.targets;
  const where = list.map(t => `${t.name} (${t.dir})`).join(", ");
  const inTurn = !a.parallel && new Set(list.map(t => t.server)).size < list.length;
  if (back) {
    const auto = a.autoDeploy && list.some(t => t.auto);
    if (!await confirmDialog({ title: `Roll back ${a.name} to ${short(commit)}?`, confirm: "Roll back",
      body: `Commit ${short(commit)} is checked out on ${where} and the deploy command builds and starts it again. This changes only the code: it does not bring back the database, the .env file or the image of that time.${auto ? ` The next push to ${a.branch} deploys the newest commit again.` : ""}` })) return false;
  } else if (!await confirmDialog({ title: commit ? `Deploy ${short(commit)} of ${a.name}?` : `Deploy ${a.name}?`, confirm: "Deploy",
    body: `${commit ? `Commit ${short(commit)}` : `The newest commit of ${a.branch}`} is checked out on ${where}, then each one's deploy command runs there.${inTurn ? " Copies on the same server deploy one by one." : ""}` })) return false;
  try {
    const r = await api.post(`/api/apps/${encodeURIComponent(a.id)}/deploy`, { targets: targets ? targets.map(t => t.id) : [], commit: commit || "" });
    toast(`Deploying ${a.name} to ${r.servers} place${r.servers > 1 ? "s" : ""}`);
    done?.();
    return true;
  } catch (e) { fail(e); }
  done?.();
  return false;
}

// deployAndWatch deploys to one target and opens the live log once the run starts.
async function deployAndWatch(a, t, done, commit, back) {
  const before = t.last ? { id: t.last.id, started: t.last.started } : null;
  if (await deployNow(a, [t], done, commit, back)) watchNewRun(a.id, t.id, before, label(a, t));
}

// ---- one app, on its own page ----------------------------------------------------------

function appPage(root, app, id) {
  const title = h("h1", {}, "App");
  const sub = h("span", { class: "sub mono" });
  const headActions = h("div", { class: "row" });
  const targetsBox = h("div", { class: "card" }, h("p", { class: "muted" }, "Loading…"));
  const commitsBox = h("div", { class: "card" });
  const setupBox = h("div", { class: "card" });
  root.append(h("div", { class: "page" },
    h("div", { class: "stack" }, h("a", { href: "#/apps", class: "back" }, "← Apps"),
      h("div", { class: "page-head" }, h("div", { class: "app-title" }, title, sub), h("span", { class: "spacer" }), headActions)),
    targetsBox, commitsBox, setupBox));

  let a = null, setupKey = "", lastSig = "", lastPaint = 0;
  let commits = null, commitsErr = "", commitsHead; // commitsHead: the branch tip they were read at

  async function load() {
    try { a = await api.get(`/api/apps/${encodeURIComponent(id)}`); }
    catch (e) {
      if (e.status === 404) { targetsBox.replaceChildren(empty("This app no longer exists", null, h("a", { href: "#/apps" }, "Back to the apps"))); stop(); return; }
      throw e;
    }
    title.textContent = a.name;
    sub.textContent = `${a.repo} · ${a.branch}`;
    // Redrawn only when something changed (or for the "ago" times, now and then): a
    // button replaced under the pointer between press and release loses the click.
    const sig = JSON.stringify(a);
    if (sig !== lastSig || Date.now() - lastPaint > 30000) {
      lastSig = sig; lastPaint = Date.now();
      renderHead();
      renderTargets();
      if (a.head === commitsHead) renderCommits(); // which servers run each commit
    }
    if (a.head !== commitsHead) { commitsHead = a.head; loadCommits(); }
    // The setup only changes when the app is edited: rebuilding it on every poll would
    // drop a selection in the key or secret.
    const key = JSON.stringify([a.updated, a.auth, a.keyPub, a.webhookSecret, a.poll, a.pollMinutes, a.polled, a.pollError, a.env]);
    if (key !== setupKey) { setupKey = key; renderSetup(); }
  }
  const reload = () => load().catch(fail);

  function renderHead() {
    headActions.replaceChildren(...[
      autoSwitch(a, reload),
      a.targets.length ? h("button", { class: "primary", type: "button", onclick: e => busy(e.currentTarget, () => deployNow(a, null, reload)) }, "Deploy to all") : null,
      h("button", { type: "button", onclick: () => editApp(a, app, reload) }, icon("edit"), "Settings"),
      h("button", { type: "button", onclick: () => editApp(a, app, c => { location.hash = appHref(c.id); }, true) }, icon("copy"), "Duplicate"),
      h("button", { class: "danger", type: "button", onclick: e => busy(e.currentTarget, removeApp) }, icon("trash"), "Delete"),
    ].filter(Boolean));
  }

  async function removeApp() {
    const dirs = [...new Set(a.targets.map(t => t.dir))].join(", ") || "its folders";
    if (!await confirmDialog({ title: `Delete ${a.name}?`, danger: true, confirm: "Delete app",
      body: `The gate stops deploying it and forgets its deploy history. Everything already running stays as it is, and ${dirs} stays on each server: stop it there with docker compose down. Remove the deploy key and the webhook from the repository too.` })) return;
    try { await api.del(`/api/apps/${encodeURIComponent(a.id)}`); toast(`${a.name} deleted`); location.hash = "#/apps"; } catch (e) { fail(e); }
  }

  // ---- servers

  function renderTargets() {
    const add = h("button", { class: "primary sm", type: "button", onclick: () => targetDialog(a, null, app, saved => { a = saved; reload(); }) }, icon("plus"), "Add server");
    const head = h("div", { class: "card-head" }, h("h2", {}, "Servers"), h("span", { class: "sub" }, "each in its own folder, with its own .env and deploy command"), h("span", { class: "spacer" }), add);
    if (!a.targets.length) {
      targetsBox.replaceChildren(head, empty("No servers yet",
        "Add the servers this app runs on. Each gets a folder, a deploy command, a .env and variables of its own. Add a server twice, in two folders, to run two copies there, such as staging and production.",
        h("button", { class: "primary", type: "button", onclick: () => add.click() }, icon("plus"), "Add server")));
      return;
    }
    const act = (text, fn, cls, aria) => h("button", { class: "ghost sm " + (cls || ""), type: "button", "aria-label": aria || null, onclick: e => busy(e.currentTarget, fn) }, text);
    const rows = a.targets.map(t => {
      const lbl = label(a, t);
      const extras = [t.auto ? (a.autoDeploy ? "deploys on every push" : "deploys on push (paused for the app)") : "deploys by hand",
        t.env?.length ? `${t.env.length} variable${t.env.length > 1 ? "s" : ""}` : "", t.envFile ? ".env" : "",
        t.command !== DEFAULT_COMMAND ? "own command" : "",
        t.checkUp ? `checks that it came up (up to ${t.checkUp} s)` : ""].filter(Boolean).join(" · ");
      return h("tr", {},
        h("td", {}, h("div", { class: "cell-main" }, t.name), h("div", { class: "dir" }, t.dir), h("div", { class: "cell-sub" }, extras)),
        h("td", {}, runBadge(t),
          t.last?.message && (t.last.state !== "succeeded" || t.last.unchecked) ? h("div", { class: t.last.state === "failed" || t.last.unchecked ? "error-text" : "cell-sub" }, t.last.message) : null,
          t.queued ? h("div", { class: "cell-sub" }, `then ${t.queued === "latest" ? "the latest commit" : short(t.queued)}`) : null,
          t.last ? h("div", { class: "cell-sub" }, `${triggerText[t.last.trigger] || t.last.trigger || ""} · ${waiting(t) ? "queued" : "started"} ${ago(t.last.started)}`) : null,
          // Not "running": what a deploy that did not succeed started may be there now.
          t.deployed && t.last?.state !== "succeeded" ? h("div", { class: "cell-sub" }, `last success ${short(t.deployed)}, ${ago(t.at)}`) : null),
        h("td", {}, h("div", { class: "actions" },
          t.missing ? null : act("Deploy", () => deployAndWatch(a, t, reload), "", `Deploy to ${lbl}`),
          running(t) && (t.last.id || waiting(t)) ? act("Cancel", () => cancel(t), "danger", `Cancel the deploy on ${lbl}`) : null,
          t.last?.id && !t.missing ? act("Log", async () => runLog(t.server, lbl, t.last.id), "", `Last deploy log on ${lbl}`) : null,
          t.missing ? null : act("History", async () => history(a, t, reload, commits), "", `Deploy history on ${lbl}`),
          act("Edit", async () => targetDialog(a, t, app, saved => { a = saved; reload(); }), "", `Edit ${lbl}`),
          act("Remove", () => removeTarget(t), "danger", `Remove ${lbl}`))));
    });
    targetsBox.replaceChildren(head, h("div", { class: "table-wrap" }, h("table", { class: "targets" }, h("tbody", {}, rows))),
      h("p", { class: "muted small" }, `Branch ${a.branch}`, a.head ? ` is at ${short(a.head)}${a.headSeen ? ` (seen ${ago(a.headSeen)})` : ""}` : "", "."));
  }

  async function cancel(t) {
    if (!await confirmDialog({ title: `Cancel the deploy on ${label(a, t)}?`, danger: true, confirm: "Cancel deploy",
      body: waiting(t) ? "It has not started yet: nothing changes on the server."
        : "The deploy is stopped where it is. Whatever its command already did stays done: containers it started keep running." })) return;
    try { await api.post(`/api/apps/${encodeURIComponent(a.id)}/cancel`, { target: t.id }); toast("Canceled"); } catch (e) { fail(e); }
    reload();
  }

  async function removeTarget(t) {
    if (!await confirmDialog({ title: `Remove ${t.name} (${t.dir}) from ${a.name}?`, danger: true, confirm: "Remove",
      body: `The gate stops deploying there and forgets the deploy history there. What already runs stays: stop it with docker compose down in ${t.dir}, and remove the folder if you no longer need it.` })) return;
    try {
      a = await api.del(`/api/apps/${encodeURIComponent(a.id)}/targets/${encodeURIComponent(t.id)}`);
      toast(`${t.name} (${t.dir}) removed`);
    } catch (e) { fail(e); }
    reload();
  }

  // ---- commits

  async function loadCommits() {
    if (!commits) renderCommits();
    try {
      const r = await api.get(`/api/apps/${encodeURIComponent(id)}/commits`);
      commits = r.commits; commitsErr = r.error || "";
    } catch (e) { commitsErr = e.message; }
    renderCommits();
  }

  // renderCommits lists the branch's newest commits and the targets running each.
  function renderCommits() {
    const head = h("div", { class: "card-head" }, h("h2", {}, "Latest commits"), h("span", { class: "sub" }, `on ${a.branch}`));
    if (!commits) { commitsBox.replaceChildren(head, h("p", { class: "muted" }, "Reading the repository…")); return; }
    if (!commits.length) {
      commitsBox.replaceChildren(head, h("div", { class: "callout warning" }, h("p", {}, commitsErr || "The branch has no commits yet.")));
      return;
    }
    const rows = commits.map(c => {
      const on = a.targets.filter(t => t.deployed === c.id);
      return h("tr", {},
        h("td", { class: "mono", title: c.id }, short(c.id)),
        h("td", {}, h("div", { class: "cell-main" }, c.subject || "(no message)"),
          h("div", { class: "cell-sub" }, [c.author, c.when ? ago(c.when) : ""].filter(Boolean).join(" · ")),
          on.length ? h("div", { class: "row" }, on.map(t => h("span", { class: "chip", title: `${t.last?.state === "succeeded" ? "Running" : "Last successful deploy"} on ${t.name} in ${t.dir}` }, label(a, t)))) : null),
        h("td", {}, h("div", { class: "actions" }, a.targets.length
          ? h("button", { class: "ghost sm", type: "button", "aria-label": `Deploy ${short(c.id)} to all servers`,
            onclick: e => busy(e.currentTarget, () => deployNow(a, null, reload, c.id)) }, "Deploy") : null)));
    });
    // replaceChildren, unlike h, would show a null as the text "null".
    commitsBox.replaceChildren(head, h("div", { class: "table-wrap" }, h("table", {}, h("tbody", {}, rows))),
      ...(commitsErr ? [h("p", { class: "error-text" }, commitsErr)] : []));
  }

  // ---- setup: access, webhook, polling, shared variables

  function renderSetup() {
    const parts = [h("div", { class: "card-head" }, h("h2", {}, "Setup"), h("span", { class: "spacer" }),
      h("button", { class: "sm", type: "button", onclick: e => busy(e.currentTarget, testAccess) }, "Test access"))];
    if (a.auth === "key") {
      const pre = h("pre", { class: "out cmd", tabindex: "0", "aria-label": "Deploy key" }, a.keyPub);
      parts.push(h("fieldset", {}, h("legend", {}, "1. Deploy key"),
        h("p", { class: "small" }, "In the repository on GitHub: ", h("strong", {}, "Settings → Deploy keys → Add deploy key"),
          ". Paste this key and leave ", h("em", {}, "Allow write access"), " off. (GitLab: Settings → Repository → Deploy keys. Gitea: Settings → Deploy keys.)"),
        pre, h("div", { class: "row" }, copyButton(() => a.keyPub, "Copy key"),
          h("button", { class: "sm", type: "button", onclick: e => busy(e.currentTarget, newKey) }, "New key"))));
    } else if (a.auth === "token") {
      parts.push(h("fieldset", {}, h("legend", {}, "1. Access"),
        h("p", { class: "small" }, "The gate signs in with the access token saved for this app. It is sent only to ", h("span", { class: "mono" }, new URL(a.repo).host), ".")));
    } else {
      parts.push(h("fieldset", {}, h("legend", {}, "1. Access"), h("p", { class: "small" }, "Public repository: no sign-in.")));
    }
    const url = hookURL(a);
    const secret = h("pre", { class: "out cmd", tabindex: "0", "aria-label": "Webhook secret" }, a.webhookSecret);
    parts.push(h("fieldset", {}, h("legend", {}, "2. Deploy on push (webhook)"),
      h("p", { class: "small" }, "In the repository: ", h("strong", {}, "Settings → Webhooks → Add webhook"),
        ". Payload URL below, content type ", h("span", { class: "mono" }, "application/json"), ", the secret below, and ", h("em", {}, "Just the push event"),
        ". GitLab: Settings → Webhooks, Secret token, Push events. Gitea and Forgejo: Settings → Webhooks → Gitea."),
      field("Payload URL", h("pre", { class: "out cmd", tabindex: "0" }, url)),
      h("div", { class: "row" }, copyButton(() => url, "Copy URL")),
      hookUnreachable() ? h("div", { class: "callout warning" }, h("p", {},
        `GitHub cannot reach ${location.origin}: this panel is open through a tunnel or a private address. Use the gate's public HTTPS domain in the URL instead (see "Give the gate its own address" in the README), or turn on polling in Settings.`)) : null,
      field("Secret", secret),
      h("div", { class: "row" }, copyButton(() => a.webhookSecret, "Copy secret"),
        h("button", { class: "sm", type: "button", onclick: e => busy(e.currentTarget, newSecret) }, "New secret")),
      h("p", { class: "muted small" }, "Only servers with auto-deploy on are deployed by a push. Pushes to other branches are ignored.")));
    parts.push(h("fieldset", {}, h("legend", {}, "3. Or poll for new commits"),
      h("p", { class: "small" }, a.poll
        ? `The core checks ${a.branch} every ${a.pollMinutes} min and deploys a new commit to the auto-deploy servers. No inbound access needed.`
        : "Off. Turn it on in Settings when GitHub cannot reach the gate."),
      a.polled ? h("p", { class: "muted small" }, `Last checked ${ago(a.polled)}`) : null,
      a.pollError ? h("div", { class: "callout critical" }, h("p", {}, a.pollError)) : null));
    parts.push(h("fieldset", {}, h("legend", {}, "Variables for every server"),
      a.env.length
        ? h("p", { class: "small" }, "Every deploy gets ", a.env.map((e, i) => [i ? ", " : "", h("span", { class: "mono" }, e.name)]),
          ". A server's own variable of the same name replaces one. Change them in Settings.")
        : h("p", { class: "small muted" }, "None. Set variables each server shares in Settings, or give each server its own.")));
    setupBox.replaceChildren(h("div", { class: "form" }, parts));
  }

  async function testAccess() {
    try {
      const r = await api.post(`/api/apps/${encodeURIComponent(a.id)}/check`);
      if (r.ok) toast(`Access works: ${a.branch} is at ${short(r.head)}`);
      else toast(r.error, "error");
    } catch (e) { fail(e); }
    reload();
  }

  async function newKey() {
    if (!await confirmDialog({ title: "Make a new deploy key?", danger: true, confirm: "New key",
      body: "Deploys use the new key from now on. Add it to the repository, and remove the old one there." })) return;
    try { await api.post(`/api/apps/${encodeURIComponent(a.id)}/key`); toast("New deploy key: add it to the repository"); } catch (e) { fail(e); }
    reload();
  }

  async function newSecret() {
    if (!await confirmDialog({ title: "Make a new webhook secret?", danger: true, confirm: "New secret",
      body: "Pushes are refused until the webhook in the repository has the new secret." })) return;
    try { await api.post(`/api/apps/${encodeURIComponent(a.id)}/secret`); toast("New secret: update the webhook"); } catch (e) { fail(e); }
    reload();
  }

  const stop = poll(load, 3000);
  return stop;
}

// ---- add or change one server of an app ----------------------------------------------

// modal opens a dialog with a scrolling body between its title and its buttons.
function modal(title) {
  const dlg = h("dialog", { class: "modal wide" });
  const close = () => { dlg.close(); dlg.remove(); };
  dlg.addEventListener("cancel", e => { e.preventDefault(); close(); });
  document.body.append(dlg);
  return { dlg, close, title: h("h2", {}, title) };
}

// targetDialog adds a server to a (t is null) or changes its target t.
function targetDialog(a, t, app, done) {
  const isNew = !t;
  const servers = app.servers.length ? app.servers : [{ id: "local", name: "This server", local: true }];
  const serverName = s => s.local ? `${s.name} (core)` : s.name;
  const server = h("select", { required: true }, servers.map(s => h("option", { value: s.id }, serverName(s))));
  if (t && !servers.some(s => s.id === t.server)) server.append(h("option", { value: t.server }, `${t.name} (removed)`));
  server.value = t?.server || servers[0].id;

  // A new target's folder: the app's name, numbered when this server already has one.
  const taken = (srv, d) => a.targets.some(o => o.id !== t?.id && o.server === srv && o.dir === d);
  const suggest = srv => {
    const base = `/opt/apps/${slug(a.name)}`;
    let d = base;
    for (let n = 2; taken(srv, d); n++) d = `${base}-${n}`;
    return d;
  };
  const dir = h("input", { type: "text", required: true, spellcheck: "false", value: t?.dir || suggest(server.value), class: "mono" });
  let dirTouched = !isNew;
  dir.addEventListener("input", () => { dirTouched = true; checkDir(); });
  server.addEventListener("change", () => { if (!dirTouched) dir.value = suggest(server.value); checkDir(); });
  const dirErr = h("div", { class: "error-text", role: "alert" });
  const checkDir = () => {
    const dup = taken(server.value, dir.value.trim());
    dirErr.textContent = dup ? `This app is already in ${dir.value.trim()} on this server: choose another folder.` : "";
    dir.setCustomValidity(dup ? "taken" : "");
    return !dup;
  };

  const command = h("textarea", { rows: "3", spellcheck: "false", class: "mono" }, t?.command || DEFAULT_COMMAND);
  const auto = h("input", { type: "checkbox", checked: t ? !!t.auto : true });
  const timeout = h("input", { type: "number", min: "1", max: "120", value: String(t?.timeoutMin || 20) });
  const pausePeaks = h("input", { type: "checkbox", checked: !t?.peaksWhileDeploying });
  // On for a new server that keeps the default command. An own script may start things
  // the check knows nothing about, so there it is the user's choice.
  const checkUp = h("input", { type: "checkbox", checked: t ? !!t.checkUp : true });
  const checkSecs = h("input", { type: "number", min: "10", max: "600", required: true, value: String(t?.checkUp || 60), "aria-label": "Seconds to wait for the app to come up" });
  checkSecs.style.width = "90px";
  let checkTouched = !isNew;
  const syncCheck = () => { checkSecs.disabled = !checkUp.checked; };
  checkUp.addEventListener("change", () => { checkTouched = true; syncCheck(); });
  command.addEventListener("input", () => {
    if (!checkTouched) { checkUp.checked = [DEFAULT_COMMAND, ""].includes(command.value.trim()); syncCheck(); }
  });
  syncCheck();
  const envFile = h("textarea", { rows: "6", spellcheck: "false", class: "mono", placeholder: "DATABASE_URL=…\nSECRET_KEY=…" }, t?.envFile || "");

  let env = envEditor(t?.env || []);
  const envHolder = h("div", {}, env.el);
  const envCount = h("span", {});
  const setCount = () => { const n = env.value().length; envCount.textContent = n ? ` (${n})` : " (optional)"; };
  envHolder.addEventListener("input", setCount);
  envHolder.addEventListener("click", () => setTimeout(setCount));
  setCount();
  const envBox = h("details", { open: t?.env?.length ? true : null },
    h("summary", {}, "Environment variables", envCount),
    h("div", { class: "stack" },
      h("p", { class: "muted small" }, a.env.length
        ? `Set for the deploy command here, after the app's shared ones (${a.env.map(e => e.name).join(", ")}): a variable of the same name replaces the shared one. Not written to disk.`
        : "Set for the deploy command here: build steps see them, and docker compose fills in ${NAME} with them. Not written to disk. Paste KEY=value lines into a name box to add many at once."),
      envHolder));
  const fileMark = h("span", {});
  const setMark = () => { fileMark.textContent = envFile.value.trim() ? "" : " (optional)"; };
  envFile.addEventListener("input", setMark);
  setMark();
  const fileBox = h("details", { open: t?.envFile ? true : null },
    h("summary", {}, ".env file", fileMark),
    h("div", { class: "stack" },
      h("p", { class: "muted small" }, "Written as .env in the folder before every deploy, readable only by root. Leave it empty to keep a .env you put there by hand."),
      envFile));

  // A new server can start from another one's settings: the folder stays its own.
  let copyNote = h("p", { class: "muted small", hidden: true });
  let copyRow = null;
  if (isNew && a.targets.length) {
    const from = h("select", {}, h("option", { value: "" }, "Start empty"),
      a.targets.map(o => h("option", { value: o.id }, `${o.name} · ${o.dir}`)));
    from.addEventListener("change", () => {
      const o = a.targets.find(x => x.id === from.value);
      if (!o) return;
      command.value = o.command; envFile.value = o.envFile || ""; timeout.value = String(o.timeoutMin || 20); auto.checked = !!o.auto;
      pausePeaks.checked = !o.peaksWhileDeploying;
      checkUp.checked = !!o.checkUp; checkSecs.value = String(o.checkUp || 60); checkTouched = true; syncCheck();
      const plain = (o.env || []).filter(e => !e.secret);
      const secrets = (o.env || []).filter(e => e.secret).map(e => e.name);
      env = envEditor(plain);
      envHolder.replaceChildren(env.el);
      setCount(); setMark();
      envBox.open = plain.length > 0 || secrets.length > 0; fileBox.open = !!o.envFile;
      copyNote.hidden = !secrets.length;
      copyNote.textContent = secrets.length ? `Secret values are never sent back to the panel, so these were not copied: add them again: ${secrets.join(", ")}.` : "";
    });
    copyRow = field("Copy settings from", from, "its command, .env and variables; the folder stays this one's");
  }

  const err = h("div", { class: "error-text", role: "alert" });
  const save = h("button", { class: "primary", type: "submit" }, isNew ? "Add server" : "Save changes");
  const m = modal(isNew ? `Add a server to ${a.name}` : `${t.name} · ${t.dir}`);
  const form = h("form", { class: "panel" }, m.title,
    h("div", { class: "modal-body" },
      copyRow, copyNote,
      h("div", { class: "form-row where" }, field("Server", server), field("Folder", dir, "on the server's host")),
      dirErr,
      h("p", { class: "muted small" }, "One folder holds one checkout. Add this server again with another folder to run a second copy there, such as staging next to production."),
      field("Deploy command", command, "runs in the folder after every checkout"),
      h("p", { class: "muted small" }, "It runs in a container with git, bash and the docker CLI (compose included), talking to the server's Docker. Lines run in order and the deploy stops at the first that fails. Use the docker CLI, not host tools like systemctl. MG_COMMIT, MG_BRANCH, MG_DIR and MG_SERVER are set."),
      h("div", { class: "form-row" }, check("Deploy on every push", auto, "and when polling finds a new commit"), field("Time limit (minutes)", timeout)),
      h("div", { class: "row" }, check("Check that it came up, waiting up to", checkUp), checkSecs, h("span", {}, "seconds")),
      h("p", { class: "muted small" }, "After the command, the deploy fails if a docker compose container from this folder exits with an error, keeps restarting or does not become healthy. A server with an older agent skips this: update it first."),
      check("Pause peak recording while deploying", pausePeaks, "a build's load is not counted as this server's peak"),
      envBox, fileBox),
    h("div", { class: "modal-foot" }, err,
      h("div", { class: "form-actions" }, h("button", { type: "button", onclick: m.close }, "Cancel"), save)));
  m.dlg.append(form);
  m.dlg.showModal();
  (isNew ? server : dir).focus();
  checkDir();

  form.addEventListener("submit", async e => {
    e.preventDefault(); err.textContent = "";
    if (!checkDir()) { dir.focus(); return; }
    const payload = { server: server.value, dir: dir.value.trim(), command: command.value, envFile: envFile.value,
      env: env.value(), timeoutMin: Number(timeout.value), auto: auto.checked,
      peaksWhileDeploying: !pausePeaks.checked, checkUp: checkUp.checked ? Number(checkSecs.value) : 0 };
    await busy(save, async () => {
      try {
        const base = `/api/apps/${encodeURIComponent(a.id)}/targets`;
        const saved = isNew ? await api.post(base, payload) : await api.put(`${base}/${encodeURIComponent(t.id)}`, payload);
        toast(isNew ? `Added ${payload.dir} on ${server.selectedOptions[0].textContent}` : "Saved");
        m.close();
        done(saved);
      } catch (ex) { err.textContent = ex.message; }
    });
  });
}

// ---- runs on one target ----------------------------------------------------------------

async function history(a, t, done, commits) {
  const box = h("div", { class: "muted" }, "Loading…");
  const d = drawer(`${a.name} on ${t.name} · ${t.dir}`, box);
  // Closed once a deploy was asked for: the list is old then, and it hides the toast.
  const asked = () => { d.close(); done(); };
  try {
    // Runs from before an app had targets carry no target: they are the deploys of
    // the app's first target on that server, the one they were moved into.
    const first = a.targets.find(o => o.server === t.server)?.id === t.id;
    const runs = await api.get(`/api/s/${encodeURIComponent(t.server)}/deploys?app=${encodeURIComponent(a.id)}&target=${encodeURIComponent(t.id)}${first ? "" : "&legacy=0"}`);
    if (!runs.length) { box.replaceChildren(empty("No deploys here yet", null)); return; }
    const back = rollsBack(runs, commits);
    const took = r => r.finished && r.started ? duration(Math.max(1000, Date.parse(r.finished) - Date.parse(r.started))) : "";
    box.className = "table-wrap";
    box.replaceChildren(h("table", {}, h("thead", {}, h("tr", {}, h("th", {}, "Started"), h("th", {}, "Commit"), h("th", {}, "Result"), h("th", {}, h("span", { hidden: true }, "Actions")))),
      h("tbody", {}, runs.map(r => h("tr", {},
        h("td", {}, new Date(r.started).toLocaleString(), h("div", { class: "cell-sub" }, `${triggerText[r.trigger] || r.trigger}${r.user ? ` · ${r.user}` : ""}`)),
        h("td", { class: "mono" }, short(r.commit) || "–"),
        h("td", {}, runStateBadge(r), r.message && r.state !== "succeeded" ? h("div", { class: "cell-sub" }, r.message) : null, took(r) ? h("div", { class: "cell-sub" }, took(r)) : null),
        h("td", {}, h("div", { class: "actions" },
          h("button", { class: "ghost sm", type: "button", onclick: () => runLog(t.server, label(a, t), r.id) }, "Log"),
          r.commit && r.state !== "running" ? h("button", { class: "ghost sm", type: "button", onclick: e => busy(e.currentTarget, () => deployAndWatch(a, t, asked, r.commit, back(r))) }, back(r) ? "Roll back" : "Deploy again") : null)))))),
      h("p", { class: "muted small" }, "Each server keeps the last 10 deploys of each folder."));
  } catch (e) { box.textContent = e.message; }
}

const runStateBadge = r => r.state === "succeeded" ? badge("good", "Succeeded") : r.state === "running" ? badge("warning", "Running")
  : r.state === "canceled" ? badge("idle", "Canceled") : badge("critical", "Failed");

function duration(ms) {
  const s = Math.max(0, Math.round(ms / 1000));
  return s < 60 ? `${s} s` : `${Math.floor(s / 60)} min ${String(s % 60).padStart(2, "0")} s`;
}

// runLog shows a deploy's log, live while it runs, under a header that follows its state.
function runLog(server, name, runID) {
  const base = `/api/s/${encodeURIComponent(server)}/deploys/${encodeURIComponent(runID)}`;
  const pre = h("pre", { class: "out logs", tabindex: "0", "aria-label": "Deploy log" });
  const status = h("span", { role: "status" }, badge("warning", "Loading…"));
  const info = h("span", { class: "muted small" });
  const msg = h("div", { class: "cell-sub", hidden: true });
  const head = h("div", { class: "log-head" }, status, info, h("span", { class: "spacer" }), copyButton(() => pre.textContent, "Copy log"));
  const ctrl = new AbortController();
  const d = drawer(`Deploy log · ${name}`, head, msg, pre);
  let run = null, timer = 0, ticker = 0;

  const paint = () => {
    if (!run) return;
    const end = run.finished ? Date.parse(run.finished) : Date.now();
    const parts = [run.commit ? `commit ${short(run.commit)}` : "", triggerText[run.trigger] || run.trigger || "", run.user || "",
      run.started ? (run.finished ? `took ${duration(end - Date.parse(run.started))}` : `running for ${duration(end - Date.parse(run.started))}`) : ""];
    info.textContent = parts.filter(Boolean).join(" · ");
  };
  async function refresh() {
    try {
      run = await api.get(base);
      status.replaceChildren(runStateBadge(run));
      msg.textContent = run.message && run.state !== "succeeded" && run.state !== "running" ? run.message : "";
      msg.hidden = !msg.textContent;
      msg.className = run.state === "failed" ? "error-text" : "cell-sub";
      paint();
      if (run.state === "running") timer = setTimeout(refresh, 3000);
      else clearInterval(ticker);
    } catch (e) { status.replaceChildren(badge("idle", "Unknown")); msg.textContent = e.message; msg.hidden = false; }
  }
  ticker = setInterval(paint, 1000);
  d.onClose(() => { ctrl.abort(); clearTimeout(timer); clearInterval(ticker); });
  refresh();
  streamInto(pre, `${base}/logs?tail=5000&follow=1`, ctrl.signal)
    .then(() => { clearTimeout(timer); refresh(); }) // the run ended: show how
    .catch(e => { if (e.name !== "AbortError") pre.append(document.createTextNode("\n" + e.message)); });
}

// watchNewRun opens the log of the deploy that starts on a target after `before` (its
// last run when Deploy was pressed). It gives up after two minutes.
async function watchNewRun(appID, targetID, before, name) {
  for (let i = 0; i < 80; i++) {
    await new Promise(r => setTimeout(r, 1500));
    let a;
    try { a = await api.get(`/api/apps/${encodeURIComponent(appID)}`); } catch { return; }
    const t = a.targets.find(x => x.id === targetID);
    const l = t?.last;
    if (!l || (l.id === before?.id && l.started === before?.started)) continue;
    if (l.id && l.id !== before?.id) { runLog(t.server, name, l.id); return; }
    if (isFinished(l.state)) return; // it could not start: the app shows why
    if (waiting(t)) { toast(`${name} deploys after the app's other copy on that server`); return; }
  }
}

const isFinished = s => s === "succeeded" || s === "failed" || s === "canceled";

// ---- variables -----------------------------------------------------------------------

// envEditor edits environment variables. A saved secret comes back without its value;
// sending it empty keeps the saved one (the server matches it by name).
function envEditor(initial) {
  const list = h("div", { class: "stack env-list" });
  const rows = [];

  function addRow(v = { name: "", value: "", secret: false }) {
    const saved = v.secret && v.set ? v.name : null; // name under which a value is saved
    const name = h("input", { type: "text", value: v.name, placeholder: "NAME", spellcheck: "false", autocomplete: "off", "aria-label": "Variable name", class: "mono" });
    const value = h("input", { type: v.secret ? "password" : "text", value: v.value || "", spellcheck: "false", autocomplete: "off", "aria-label": "Value" });
    const secret = h("input", { type: "checkbox", checked: !!v.secret });
    const sync = () => {
      value.type = secret.checked ? "password" : "text";
      const keeps = saved && secret.checked && name.value.trim() === saved;
      value.placeholder = keeps ? "Saved. Type to replace" : "value";
      // Renamed, or no longer secret: the saved value is not sent back, so ask for it.
      value.required = !!saved && !keeps;
    };
    secret.addEventListener("change", sync);
    name.addEventListener("input", sync);
    name.addEventListener("paste", e => {
      const parsed = parseEnv(e.clipboardData?.getData("text") || "");
      if (!parsed.length) return; // a plain name: paste as usual
      e.preventDefault();
      const [first, ...more] = parsed;
      name.value = first.name; value.value = first.value; sync();
      for (const p of more) {
        const same = rows.find(r => r.name.value.trim() === p.name);
        if (same) same.value.value = p.value;
        else addRow({ name: p.name, value: p.value, secret: false });
      }
    });
    const del = h("button", { class: "ghost icon", type: "button", "aria-label": "Remove variable", title: "Remove" }, icon("trash"));
    const r = { name, value, secret, el: h("div", { class: "env-row" }, name, value, h("label", { class: "check small", title: "Hide the value once saved" }, secret, h("span", {}, "Secret")), del) };
    del.addEventListener("click", () => { r.el.remove(); rows.splice(rows.indexOf(r), 1); });
    sync();
    rows.push(r);
    list.append(r.el);
    return r;
  }

  initial.forEach(addRow);
  const add = h("button", { class: "sm", type: "button" }, icon("plus"), "Add variable");
  add.addEventListener("click", () => addRow().name.focus());
  return {
    el: h("div", { class: "stack" }, list, h("div", { class: "row" }, add)),
    value: () => rows.map(r => ({ name: r.name.value.trim(), value: r.value.value, secret: r.secret.checked }))
      .filter(v => v.name || v.value),
  };
}

// parseEnv reads KEY=value lines, as in a .env file.
function parseEnv(text) {
  const out = [];
  for (let line of text.split(/\r?\n/)) {
    line = line.trim();
    if (!line || line.startsWith("#")) continue;
    line = line.replace(/^export\s+/, "");
    const i = line.indexOf("=");
    if (i < 1) continue;
    let v = line.slice(i + 1).trim();
    if (v.length >= 2 && (v[0] === '"' || v[0] === "'") && v.at(-1) === v[0]) v = v.slice(1, -1);
    out.push({ name: line.slice(0, i).trim(), value: v });
  }
  return out;
}

// ---- add or change an app: what its servers share ---------------------------------------

// editApp adds an app (a is null), changes a, or with copy adds a new app filled in from a.
function editApp(a, app, done, copy = false) {
  const isNew = !a || copy;
  const name = h("input", { type: "text", required: true, maxlength: "64", value: copy ? `${a.name} copy`.slice(0, 64) : a?.name || "", placeholder: "shop" });
  const repo = h("input", { type: "text", required: true, value: a?.repo || "", placeholder: "git@github.com:owner/repo.git", spellcheck: "false" });
  const branch = h("input", { type: "text", required: true, value: a?.branch || "master", spellcheck: "false" });
  const authSel = h("select", {}, [["key", "Deploy key (SSH URL)"], ["token", "Access token (HTTPS URL)"], ["none", "Public repository"]]
    .map(([v, l]) => h("option", { value: v }, l)));
  authSel.value = a?.auth || "key";
  const token = h("input", { type: "password", autocomplete: "off", spellcheck: "false",
    placeholder: a?.hasToken ? "Saved. Paste to replace" : "github_pat_… or glpat-…" });
  const tokenField = field("Access token", token, "read access to the repository is enough");
  const env = envEditor(a?.env || []);
  const pollOn = h("input", { type: "checkbox", checked: !!a?.poll });
  const pollMin = h("input", { type: "number", min: "1", max: "1440", value: String(a?.pollMinutes || 2) });
  const oneByOne = h("input", { type: "checkbox", checked: !a?.parallel });
  const clearHosts = h("input", { type: "checkbox" });

  const syncAuth = () => {
    tokenField.hidden = authSel.value !== "token";
    repo.placeholder = authSel.value === "key" ? "git@github.com:owner/repo.git" : "https://github.com/owner/repo.git";
  };
  authSel.addEventListener("change", syncAuth);
  syncAuth();

  const err = h("div", { class: "error-text", role: "alert" });
  const save = h("button", { class: "primary", type: "submit" }, isNew ? "Add app" : "Save changes");
  const form = h("form", { class: "form" },
    field("Name", name),
    h("fieldset", {}, h("legend", {}, "Repository"),
      field("Repository URL", repo, "SSH for a deploy key, HTTPS for a token or a public repository"),
      h("div", { class: "form-row" }, field("Access", authSel), field("Branch", branch, "deployed, and watched for pushes")),
      tokenField,
      authSel.value === "key" && !a ? h("p", { class: "muted small" }, "The gate makes a deploy key for this app. After saving, add it to the repository.") : null,
      copy && a.auth === "key" ? h("p", { class: "muted small" }, "With the same repository the copy uses the same deploy key. With another one, the gate makes a new key to add there.") : null,
      !isNew && a.knownHosts ? check("Forget the git server's pinned SSH host key", clearHosts, "Only if that server really changed its key.") : null),
    h("fieldset", {}, h("legend", {}, "Variables for every server"),
      h("p", { class: "muted small" }, "Optional. Every server's deploy command gets these; a server's own variable of the same name replaces one. Each server's folder, deploy command and .env are set on the app's page, under Servers."),
      env.el),
    h("fieldset", {}, h("legend", {}, "Find new commits"),
      h("p", { class: "muted small" }, "Pushes arrive by webhook (set up on the app's page). Polling works without any inbound access."),
      h("div", { class: "row" }, check("Also check the branch every", pollOn), pollMin, h("span", {}, "minutes"))),
    h("fieldset", {}, h("legend", {}, "Copies on the same server"),
      check("Deploy one by one", oneByOne, "When the app is on a server more than once, each copy waits for the one before it to finish. Different servers still deploy at the same time.")),
    err, h("div", { class: "form-actions" }, h("button", { type: "button", onclick: () => dr.close() }, "Cancel"), save));
  pollMin.style.width = "90px";
  if (copy) form.prepend(h("p", { class: "muted small" }, `A new app with the repository, access and shared variables of ${a.name}, its token and secret values included. Its servers are not copied, since a copy in the same folders would overwrite ${a.name}: add them on the new app's page, in other folders.`));
  else if (!a) form.prepend(h("p", { class: "muted small" }, "First the repository and how to reach it. After saving, add the servers it runs on, each with its own folder, .env and deploy command."));
  const dr = drawer(copy ? `Duplicate ${a.name}` : isNew ? "Add app" : `${a.name} settings`, form);
  name.focus();

  form.addEventListener("submit", async e => {
    e.preventDefault(); err.textContent = "";
    const payload = {
      name: name.value.trim(), repo: repo.value.trim(), branch: branch.value.trim(), auth: authSel.value, token: token.value.trim(),
      env: env.value(), poll: pollOn.checked, pollMinutes: Number(pollMin.value), parallel: !oneByOne.checked, clearKnownHosts: clearHosts.checked, copyFrom: copy ? a.id : "",
    };
    await busy(save, async () => {
      try {
        const saved = isNew ? await api.post("/api/apps", payload) : await api.put(`/api/apps/${encodeURIComponent(a.id)}`, payload);
        toast(`${saved.name} saved`);
        dr.close();
        done(saved);
      } catch (ex) { err.textContent = ex.message; }
    });
  });
}
