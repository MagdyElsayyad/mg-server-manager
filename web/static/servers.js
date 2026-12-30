import { h, icon } from "./dom.js";
import { api, bytes, pct, ago, toast, fail, busy, confirmDialog, drawer, badge, empty, field, check, meter, poll, setAuthLost } from "./lib.js";

// ---- Servers: the core's own server and every agent it controls ----------------

function stateBadge(s) {
  if (s.local) return badge("good", "Core");
  if (s.status.online) return badge("good", "Online");
  if (s.status.paired) return badge("critical", "Offline");
  return badge("warning", "Waiting for the agent");
}

export function servers(root, app) {
  const body = h("div", {});
  const add = h("button", { class: "primary", type: "button", onclick: () => editServer(null, load) }, icon("plus"), "Add server");
  const checkBtn = h("button", { type: "button", onclick: e => busy(e.currentTarget, checkAll) }, "Check for updates");
  const allBtn = h("button", { type: "button", hidden: true, onclick: e => busy(e.currentTarget, updateAll) });
  root.append(h("div", { class: "page" },
    h("div", { class: "page-head" }, h("h1", {}, "Servers"), h("span", { class: "sub" }, "This core and every server it controls"), h("span", { class: "spacer" }),
      checkBtn, allBtn, add),
    body));

  let list = [], coreVersion = "", alive = true, firstLoad = true;
  // Per server: the node's own update state (GET /update), and what this page is doing.
  const upd = {}, tracking = {};

  async function load() {
    const r = await api.get("/api/servers");
    list = r.servers; coreVersion = r.version;
    render();
    app.refreshServers();
    if (firstLoad) { firstLoad = false; await Promise.all(list.filter(online).map(fetchUpdate)); render(); }
  }

  const online = s => s.local || s.status.online;
  const updPath = s => `/api/s/${encodeURIComponent(s.id)}/update`;

  async function fetchUpdate(s) {
    try { upd[s.id] = await api.get(updPath(s)); } catch { delete upd[s.id]; }
  }

  // ---- updates --------------------------------------------------------------------

  async function checkAll() {
    const targets = list.filter(online);
    await Promise.all(targets.map(async s => {
      try { upd[s.id] = await api.post(updPath(s), { action: "check" }); }
      catch (e) { if (e.status !== 409) { upd[s.id] = { state: "failed", message: e.message }; } }
      render();
      for (let i = 0; i < 300 && alive && upd[s.id]?.state === "checking"; i++) {
        await sleep(2000);
        await fetchUpdate(s);
        render();
      }
    }));
    const n = targets.filter(s => upd[s.id]?.state === "available").length;
    const failed = targets.filter(s => upd[s.id]?.state === "failed").length;
    toast(n ? `${n} server${n > 1 ? "s have" : " has"} an update ready` : failed ? "Some servers could not check: see the Version column" : "Every server runs the newest image",
      failed && !n ? "error" : "ok");
  }

  async function updateAll() {
    const agents = list.filter(s => !s.local && online(s) && upd[s.id]?.state === "available");
    const core = list.find(s => s.local && upd[s.id]?.state === "available");
    const names = [...agents, ...(core ? [core] : [])].map(s => s.name).join(", ");
    if (!await confirmDialog({ title: "Update every server?", confirm: "Update all",
      body: `In turn: ${names}. Each one restarts on the new image and is unreachable for about a minute; websites keep running. ` +
        `The core goes last${core ? ": the panel then reloads and you sign in again" : ""}. If a server's new version does not start, its previous version is put back and the rest wait.` })) return;
    for (const s of agents) {
      if (!await updateOne(s, false)) { toast(`Stopped: ${s.name} did not update, so the others were left as they are`, "error"); return; }
    }
    if (core) await updateOne(core, false);
  }

  // updateOne installs the update on one server and follows it until the node is back.
  async function updateOne(s, ask = true) {
    if (ask && !await confirmDialog({ title: `Update ${s.name}?`, confirm: "Update",
      body: s.local
        ? "The core downloads the newest image and restarts on it. The panel is unavailable for about a minute, then reloads: sign in again. Websites keep running. If the new version does not start, the previous one is put back."
        : `${s.name} downloads the newest image and restarts its agent on it. It is unreachable for about a minute; its websites keep running. If the new version does not start, the previous one is put back.` })) return false;
    tracking[s.id] = "Downloading the newest image…";
    render();
    // Once the core restarts, its sign-ins are gone: reload, so the sign-in page and
    // everything after it come from the new version.
    const prevAuthLost = s.local ? setAuthLost(() => location.reload()) : null;
    try {
      // The process that takes the update: an answer from another one means the node
      // restarted, even if the restart fell between two polls. Older nodes leave it out.
      let before = upd[s.id]?.started;
      try { upd[s.id] = await api.post(updPath(s), { action: "apply" }); before = upd[s.id].started; }
      catch (e) { if (e.status !== 409) throw e; }
      let sawRestart = false, idleSince = 0;
      for (let i = 0; alive && i < 240; i++) {
        await sleep(2500);
        let v;
        try {
          v = s.local ? await localUpdate() : await api.get(updPath(s));
        } catch (e) {
          if (e.lostSession) { location.reload(); return true; } // the core restarted: its sign-ins are gone
          sawRestart = true; tracking[s.id] = "Restarting…"; render();
          continue;
        }
        upd[s.id] = v;
        if (v.started !== before) sawRestart = true;
        if (v.state === "checking") tracking[s.id] = "Downloading the newest image…";
        else if (v.state === "restarting") { sawRestart = true; tracking[s.id] = "Restarting…"; }
        else if (v.state === "up-to-date" && !sawRestart) { toast(`${s.name} already runs the newest image`); return true; }
        else if (v.state === "failed") { toast(`${s.name}: ${v.message}`, "error"); return false; }
        else if (v.state === "" && sawRestart) {
          // A fresh process answers. Its result comes once the helper has finished.
          if (v.last) return finished(s, v);
          idleSince ||= Date.now();
          tracking[s.id] = "Finishing…";
          if (Date.now() - idleSince > 180000) { toast(`${s.name} is back on ${v.version}`); return true; }
        }
        render();
      }
      toast(`${s.name} has not come back after 10 minutes: check it on the server with docker ps`, "error");
      return false;
    } catch (e) {
      fail(e);
      return false;
    } finally {
      if (prevAuthLost) setAuthLost(prevAuthLost);
      delete tracking[s.id];
      if (alive) { await load().catch(() => {}); render(); }
    }
  }

  function finished(s, v) {
    if (!v.last.ok) { toast(`${s.name} did not update: ${v.last.message}`, "error"); return false; }
    if (s.local) {
      toast(`The core now runs ${v.version}. Reloading…`);
      setTimeout(() => location.reload(), 1500);
    } else {
      toast(`${s.name} now runs ${v.version}`);
    }
    return true;
  }

  // The core's own update state, read without the panel's sign-in handling: once the
  // core has restarted, every session is gone and the answer is 401.
  async function localUpdate() {
    const res = await fetch("/api/s/local/update", { credentials: "same-origin" });
    if (res.status === 401) throw Object.assign(new Error("signed out"), { lostSession: true });
    if (!res.ok) throw new Error(`HTTP ${res.status}`);
    return res.json();
  }

  function updateCell(s) {
    if (tracking[s.id]) return h("div", { class: "cell-sub" }, tracking[s.id]);
    const u = upd[s.id];
    if (!u) return null;
    const recent = (t, hours) => t && Date.now() - Date.parse(t) < hours * 3600000;
    switch (u.state) {
      case "checking": return h("div", { class: "cell-sub" }, "Checking…");
      case "restarting": return h("div", { class: "cell-sub" }, "Restarting…");
      case "available": return h("div", {}, badge("warning", `${u.latest} ready`));
      case "up-to-date": return h("div", { class: "cell-sub" }, "Up to date");
      case "failed": return h("div", { class: "error-text" }, u.message);
    }
    if (u.last && !u.last.ok && recent(u.last.at, 72)) {
      return h("div", {}, h("div", { class: "error-text" }, "Last update failed"),
        h("button", { class: "ghost sm", type: "button", onclick: () => showUpdateLog(s, u.last) }, "Details"));
    }
    if (u.last?.ok && recent(u.last.at, 24)) return h("div", { class: "cell-sub" }, `updated ${ago(u.last.at)}`);
    return null;
  }

  function render() {
    const rows = list.map(s => {
      const o = s.status.overview ? safeParse(s.status.overview) : null;
      const x = o?.host;
      const open = h("a", { href: `#/${encodeURIComponent(s.id)}/overview`, class: "cell-main" }, s.name);
      const act = (text, fn, cls) => h("button", { class: "ghost sm " + (cls || ""), type: "button", "aria-label": `${text} ${s.name}`, onclick: e => busy(e.currentTarget, fn) }, text);
      const versionWarn = !s.local && s.status.version && coreVersion && s.status.version !== coreVersion;
      return h("tr", {},
        h("td", {}, open, h("div", { class: "cell-sub" },
          s.local ? "where this panel runs" : s.dialIn ? (s.address ? `connects from ${s.address}` : "connects to this core") : `${s.address}:${s.port}`,
          s.status.hostname && s.status.hostname !== s.name ? ` · ${s.status.hostname}` : "")),
        h("td", {}, stateBadge(s),
          !s.local && !s.status.online && s.status.error ? h("div", { class: "error-text" }, s.status.error) : null,
          !s.local && s.status.lastSeen && !s.status.online ? h("div", { class: "cell-sub" }, `last seen ${ago(s.status.lastSeen)}`) : null),
        h("td", { class: "num" }, x ? meterCell(x.cpu, pct(x.cpu)) : "–"),
        h("td", { class: "num" }, x ? meterCell(x.memPct, `${bytes(x.memUsed, true)} / ${bytes(x.memTotal, true)}`) : "–"),
        h("td", { class: "num" }, x && x.diskTotal ? meterCell(x.diskPct, pct(x.diskPct), 75, 85) : "–"),
        h("td", {}, o ? `${o.containers.running}/${o.containers.total}` : "–",
          o?.alerts?.length ? h("div", {}, badge("critical", `${o.alerts.length} alert${o.alerts.length > 1 ? "s" : ""}`)) : null),
        h("td", {}, s.status.version || "–", versionWarn ? h("div", { class: "cell-sub" }, `core is ${coreVersion}`) : null, updateCell(s)),
        h("td", {}, h("div", { class: "actions" },
          h("button", { class: "ghost sm", type: "button", onclick: () => { location.hash = `#/${encodeURIComponent(s.id)}/overview`; } }, "Open"),
          online(s) ? h("button", { class: "ghost sm", type: "button", "aria-label": `Update ${s.name}`, disabled: tracking[s.id] ? true : null,
            onclick: e => busy(e.currentTarget, () => updateOne(s)) }, "Update") : null,
          s.local ? null : act("Install command", () => showToken(s, "get")),
          s.local ? null : act("Edit", () => editServer(s, load)),
          s.local ? null : act("New token", () => newToken(s)),
          s.local ? null : act("Remove", () => remove(s), "danger"))));
    });
    const table = h("div", { class: "card table-wrap" }, h("table", {},
      h("thead", {}, h("tr", {}, h("th", {}, "Server"), h("th", {}, "State"), h("th", { class: "num" }, "CPU"), h("th", { class: "num" }, "Memory"),
        h("th", { class: "num" }, "Disk"), h("th", {}, "Containers"), h("th", {}, "Version"), h("th", {}, h("span", { hidden: true }, "Actions")))),
      h("tbody", {}, rows)));
    body.replaceChildren(table, list.length === 1 ? h("div", { class: "card" }, empty("No other servers yet",
      "Add a server here to get its token and install command. Run that command on the server: it installs mg-server-gate-agent, which only lets this core in.", add.cloneNode(true))) : "");
    body.querySelector(".empty button")?.addEventListener("click", () => editServer(null, load));
    const ready = list.filter(s => online(s) && upd[s.id]?.state === "available").length;
    allBtn.hidden = ready < 1;
    allBtn.textContent = `Update all (${ready})`;
    allBtn.disabled = Object.keys(tracking).length > 0;
    checkBtn.disabled = Object.keys(tracking).length > 0;
  }

  async function newToken(s) {
    if (!await confirmDialog({ title: `New token for ${s.name}?`, body: "The current token stops working at once, and the agent goes offline until you set it up again with the new token (or paste the new token into GATE_AGENT_TOKEN in its .env and run docker compose up -d).", confirm: "Make a new token", danger: true })) return;
    await showToken(s, "new");
    load();
  }

  async function remove(s) {
    if (!await confirmDialog({ title: `Remove ${s.name}?`, body: "This core stops controlling it. The agent keeps running on that server but nothing can use it: stop it there with docker compose down.", confirm: "Remove server", danger: true })) return;
    try { await api.del(`/api/servers/${encodeURIComponent(s.id)}`); toast(`${s.name} removed`); } catch (e) { fail(e); }
    load();
  }

  const stop = poll(load, 15000);
  return () => { alive = false; stop(); };
}

const sleep = ms => new Promise(r => setTimeout(r, ms));

function showUpdateLog(s, last) {
  drawer(`Last update of ${s.name}`,
    h("div", { class: "callout critical" }, h("p", {}, last.message)),
    h("p", { class: "muted small" }, last.at ? `Ended ${new Date(last.at).toLocaleString()}. ` : "",
      "The previous version was put back. The update helper's log:"),
    h("pre", { class: "out", tabindex: "0" }, last.log || "(empty)"));
}

function safeParse(v) {
  if (typeof v === "object") return v;
  try { return JSON.parse(v); } catch { return null; }
}

function meterCell(v, text, warn, crit) {
  const m = meter(v, warn, crit);
  m.style.marginTop = "4px";
  return h("div", { class: "stack" }, text, m);
}

function copyButton(getText, label = "Copy") {
  const b = h("button", { class: "sm", type: "button" }, icon("copy"), label);
  b.addEventListener("click", async () => {
    try { await navigator.clipboard.writeText(getText()); toast("Copied"); }
    catch { toast("Your browser blocked copying: select the text and copy it by hand", "error"); }
  });
  return b;
}

// showToken shows (mode "get") or replaces (mode "new") a server's token, with the
// command that installs the agent. Mode "switch" shows how to change an installed one.
async function showToken(s, mode) {
  let t;
  try {
    t = mode === "new" ? await api.post(`/api/servers/${encodeURIComponent(s.id)}/token`) : await api.get(`/api/servers/${encodeURIComponent(s.id)}/token`);
  } catch (e) { fail(e); return; }
  if (mode === "switch") { switchDrawer(t); return; }
  installDrawer(t, mode === "new" ? `New token for ${t.name}` : `Install the agent on ${t.name}`);
}

// dialInDrawer is installDrawer for a server whose agent connects to this core.
function dialInDrawer(t, title) {
  const addrIn = h("input", { type: "text", value: t.connect, spellcheck: "false" });
  const cmd = h("pre", { class: "out cmd", tabindex: "0", "aria-label": "Install command" });
  const tok = h("pre", { class: "out cmd", tabindex: "0", "aria-label": "Token" }, t.token);
  const build = () => t.command.replace(`-connect '${t.connect}'`, () => `-connect '${addrIn.value.trim().replace(/'/g, "")}'`);
  const sync = () => { cmd.textContent = build(); };
  addrIn.addEventListener("input", sync);
  sync();
  drawer(title,
    h("ol", { class: "stack steps" },
      h("li", {}, h("strong", {}, "Where the agent finds this core. "),
        "This core's public IP and its link port (GATE_LINK_LISTEN). Change the port if you published it under another number. A domain works only if it points straight at this server: a proxy such as Cloudflare does not pass this port on."),
      field("This core's address and link port", addrIn),
      h("li", {}, h("strong", {}, "Open that port on this core, "), "in its cloud firewall or security group. The new server needs no open port for the gate."),
      h("li", {}, h("strong", {}, "On the new server, "), "with Docker installed, run:"),
      cmd, h("div", { class: "row" }, copyButton(build, "Copy command")),
      h("li", {}, "Within about 15 seconds the server shows as ", h("strong", {}, "Online"), " here. If not, the agent's log says why: docker logs mg-server-gate-agent.")),
    h("details", {}, h("summary", {}, "Only the token, or an agent that is already installed"),
      h("div", { class: "stack" }, h("p", { class: "muted small" }, "In its .env, put the token in GATE_AGENT_TOKEN and the address above in GATE_AGENT_CONNECT. Then run the agent's setup again from the newest image (docker run --pull always) with only -force, then docker compose pull and docker compose up -d. An older agent ignores GATE_AGENT_CONNECT. For a new token alone, docker compose up -d is enough."), tok,
        h("div", { class: "row" }, copyButton(() => t.token, "Copy token")))),
    h("div", { class: "callout warning" }, h("p", {}, "The token lets a server join as this server. Treat it like a password: anyone who has it and can reach this core's link port could pretend to be it.")));
}

// switchDrawer says what to change on a server that was just switched to the other
// direction. Its .env exists, and setup keeps that, so the install command does not do it.
function switchDrawer(t) {
  const lines = t.dialIn ? `GATE_AGENT_CONNECT=${t.connect}` : `GATE_AGENT_ALLOW=${t.allow}\nGATE_AGENT_PORT=${t.port}`;
  const cmd = `sudo docker run --pull always --rm -it \\
  -v /var/run/docker.sock:/var/run/docker.sock \\
  -v /opt/mg-server-gate-agent:/out \\
  ${t.image} setup -force
cd /opt/mg-server-gate-agent && sudo docker compose pull && sudo docker compose up -d`;
  const block = (text, label) => [h("pre", { class: "out cmd", tabindex: "0", "aria-label": label }, text), h("div", { class: "row" }, copyButton(() => text))];
  drawer(`Now change the agent on ${t.name}`,
    h("p", { class: "muted" }, "Until then the server shows as offline here. Its token stays the same."),
    h("ol", { class: "stack steps" },
      h("li", {}, h("strong", {}, "In /opt/mg-server-gate-agent/.env on that server, "),
        t.dialIn ? "add this core's public IP and link port. Change the port if you published it under another number:"
          : "remove the GATE_AGENT_CONNECT line, and set this core's public IP and the port it connects to:"),
      block(lines, "Lines for .env"),
      h("li", {}, h("strong", {}, "Then run there: "), t.dialIn ? "it writes the docker-compose.yml that fits, and fetches the newest image, because an older agent does not know this option."
        : "it writes the docker-compose.yml that publishes this port again, and fetches the newest image."),
      block(cmd, "Commands"),
      h("li", {}, t.dialIn ? "Open the link port on this core, in its cloud firewall or security group." : `Open port ${t.port} in that server's cloud firewall or security group, for this core's IP only.`)));
}

function installDrawer(t, title) {
  if (t.dialIn) { dialInDrawer(t, title); return; }
  const allowIn = h("input", { type: "text", value: t.allow, spellcheck: "false" });
  const cmd = h("pre", { class: "out cmd", tabindex: "0", "aria-label": "Install command" });
  const tok = h("pre", { class: "out cmd", tabindex: "0", "aria-label": "Token" }, t.token);
  const build = () => t.command.replace(`-allow '${t.allow}'`, `-allow '${allowIn.value.trim().replace(/'/g, "")}'`);
  const sync = () => { cmd.textContent = build(); };
  allowIn.addEventListener("input", sync);
  sync();
  drawer(title,
    h("ol", { class: "stack steps" },
      h("li", {}, h("strong", {}, "Allow only this core. "),
        "The agent drops every connection that does not come from these addresses. This is filled in with this core's public IP, the address it connects from. Several are comma separated. Avoid a domain: one behind a proxy such as Cloudflare resolves to the proxy's addresses, and the agent then refuses the core."),
      field("This core's public IP", allowIn),
      h("li", {}, h("strong", {}, "On the new server, "), `with Docker installed, run:`),
      cmd, h("div", { class: "row" }, copyButton(build, "Copy command")),
      h("li", {}, h("strong", {}, `Open port ${t.port} `), "in that server's cloud firewall or security group, for this core's IP only. Ports 80 and 443 too if it will serve websites."),
      h("li", {}, "Within about 15 seconds the server shows as ", h("strong", {}, "Online"), " here.")),
    h("details", {}, h("summary", {}, "Only the token"),
      h("div", { class: "stack" }, h("p", { class: "muted small" }, "For an agent that is already installed: put it in GATE_AGENT_TOKEN in its .env, then run docker compose up -d."), tok,
        h("div", { class: "row" }, copyButton(() => t.token, "Copy token")))),
    h("div", { class: "callout warning" }, h("p", {}, "The token lets a server join as this server. Treat it like a password: anyone who has it and can answer on the address above could pretend to be it.")));
}

function editServer(s, done) {
  const isNew = !s;
  const name = h("input", { type: "text", required: true, maxlength: "64", value: s?.name || "", placeholder: "web-2" });
  const addr = h("input", { type: "text", required: true, value: s?.dialIn ? "" : s?.address || "", placeholder: "203.0.113.20 or web-2.example.com", spellcheck: "false" });
  const port = h("input", { type: "number", min: "1", max: "65535", required: true, value: String(s?.port || 7443) });
  const dialIn = h("input", { type: "checkbox", checked: s?.dialIn ? true : null });
  const err = h("div", { class: "error-text", role: "alert" });
  const save = h("button", { class: "primary", type: "submit" }, isNew ? "Create token" : "Save changes");
  const reach = h("div", { class: "stack" },
    h("div", { class: "form-row" }, field("Server address", addr, "IP or domain this core connects to"), field("Agent port", port)),
    h("p", { class: "muted small" }, "Any free port except 80 and 443. The agent opens it only for this core."));
  const switched = h("p", { class: "muted small" });
  const showReach = () => {
    reach.hidden = addr.disabled = port.disabled = dialIn.checked;
    switched.hidden = isNew || dialIn.checked === !!s.dialIn;
    switched.textContent = "The agent must be changed too, or the server stays offline. The steps come after you save.";
  };
  dialIn.addEventListener("change", showReach);
  showReach();
  const form = h("form", { class: "form" },
    h("p", { class: "muted" }, isNew
      ? "Tell the core where it will find the new server. Next you get a token and a command to run on that server."
      : "Changing the address or port only changes where this core connects. The agent keeps its token."),
    field("Name", name, "shown in this panel"),
    check("This server cannot be reached from the core: let it connect", dialIn, "For a server behind NAT or a firewall. Its agent connects to this core, which needs GATE_LINK_LISTEN in its .env and that port published."),
    reach, switched, err, h("div", { class: "form-actions" }, h("button", { type: "button", onclick: () => dr.close() }, "Cancel"), save));
  const dr = drawer(isNew ? "Add server" : `Edit ${s.name}`, form);
  name.focus();
  form.addEventListener("submit", async e => {
    e.preventDefault(); err.textContent = "";
    const payload = dialIn.checked ? { name: name.value.trim(), dialIn: true }
      : { name: name.value.trim(), address: addr.value.trim(), port: Number(port.value) };
    await busy(save, async () => {
      try {
        if (isNew) {
          const t = await api.post("/api/servers", payload);
          dr.close();
          installDrawer(t, `Install the agent on ${t.name}`);
        } else {
          await api.put(`/api/servers/${encodeURIComponent(s.id)}`, payload);
          toast(`${payload.name} saved`);
          dr.close();
          if (dialIn.checked !== !!s.dialIn) await showToken(s, s.paired ? "switch" : "get");
        }
        done();
      } catch (ex) { err.textContent = ex.message; }
    });
  });
}
