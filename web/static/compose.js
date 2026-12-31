// The compose file of a project, in a drawer: see it, change it, start it again. The
// server decides what may be changed and checks every file before it is put in place.
import { h } from "./dom.js";
import { ApiError, nodeOf, current, ago, stripAnsi, poll, busy, confirmDialog, drawer, badge, field } from "./lib.js";
import { diffLines, onlyChanges, lineEnds } from "./compose-diff.js";

// Edits not saved yet, by server and project: one click beside the drawer closes it.
const drafts = new Map();

const noAnswer = "No answer from the gate. It may be restarting";
const upText = "Containers whose settings changed are recreated and are down for a moment. Services started with --scale go back to the number of containers the file asks for.";
const actionText = { save: "Save", apply: "Save and apply", restore: "Put the old file back", up: "Redeploy" };

export function composeButton(project) {
  return h("button", { class: "ghost sm", type: "button", "aria-label": `Compose file of ${project}`, onclick: () => openCompose(project) }, "Compose file");
}

function openCompose(project) {
  const on = nodeOf(current.id), base = `/compose/${encodeURIComponent(project)}`, key = `${current.id}/${project}`;
  const box = h("div", { class: "stack compose" }, h("div", { class: "muted" }, "Loading…"));
  let stop = () => {}, closed = false;
  const d = drawer(`Compose file · ${project}`, box);
  d.onClose(() => { closed = true; stop(); });

  // Shows one view of the drawer. Its first heading gets the focus, as the button that was
  // pressed is gone.
  function show(...content) {
    stop();
    stop = () => {};
    if (closed) return;
    box.replaceChildren(...content.flat().filter(Boolean));
    box.querySelector("h3")?.focus();
  }
  const title = text => h("h3", { tabindex: "-1" }, text);
  const errorBox = () => h("div", { class: "error-text", role: "alert" });
  const button = (label, fn, cls) => h("button", { type: "button", class: cls, onclick: e => busy(e.currentTarget, fn) }, label);

  // Signed out: the sign-in form is behind this drawer. The edits are in drafts.
  const signedOut = e => e instanceof ApiError && e.status === 401 && (d.close(), true);

  async function load() {
    try {
      const v = await on.get(base);
      if (v.job?.state === "running") showJob(v.job);
      else showFile(v);
    } catch (e) {
      if (closed || signedOut(e)) return;
      if (!(e instanceof ApiError)) {
        show(h("div", { class: "error-text", role: "alert" }, `${noAnswer}.`), h("div", { class: "form-actions" }, button("Try again", load, "primary")));
        return;
      }
      const old = e.status === 404 && !e.body.gone;
      show(h("div", { class: "error-text", role: "alert" }, old ? "Update this server's agent to see its compose files." : e.message));
    }
  }

  function facts(v) {
    const j = v.job;
    return [
      h("p", { class: "muted small" }, "Folder on the server: ", h("span", { class: "mono" }, v.dir),
        v.envFile ? h("span", {}, ". It has a .env file, which is not shown here.") : null),
      j ? h("div", { class: "row small" }, h("span", { class: "muted" }, `Last job here: ${actionText[j.action] || j.action}, ${ago(j.finished)}`),
        stateBadge(j), h("button", { class: "ghost sm", type: "button", onclick: () => showJob(j) }, "Show log")) : null,
    ];
  }

  function showFile(v) {
    if (v.locked) {
      show(facts(v), h("div", { class: "callout" }, h("h3", { tabindex: "-1" }, "View only"), h("p", {}, v.locked)),
        v.files.map(f => h("div", { class: "stack" }, h("div", { class: "mono small" }, f.path),
          f.error ? h("div", { class: "error-text" }, f.error) : h("pre", { class: "out", tabindex: "0", "aria-label": f.path }, f.text))));
      return;
    }
    const file = v.files[0];
    // A textarea only knows \n. A file with only \r\n gets them back when it is saved.
    const ends = lineEnds(file.text), saved = file.text.replace(/\r\n?/g, "\n");
    const draft = drafts.get(key);
    const area = h("textarea", { class: "compose-text", spellcheck: "false", autocapitalize: "off", autocomplete: "off", wrap: "off", value: draft ? draft.text : saved });
    const note = h("p", { class: "muted small", role: "status" });
    if (draft && draft.text !== saved) {
      note.textContent = draft.hash === file.hash ? "These are your edits from before. They are not saved yet."
        : "These are your edits from before, not saved yet. The file on the server has changed since: the review compares them with the file as it is now.";
    }
    const err = errorBox();
    const review = button("Review changes", () => showReview(v, file, saved, area.value, ends), "primary");
    const discard = button("Discard changes", () => { area.value = saved; note.textContent = ""; sync(); area.focus(); });
    const redeploy = button("Redeploy", async () => {
      if (!await confirmDialog({ title: `Redeploy ${project}?`, confirm: "Redeploy",
        body: `Runs docker compose up -d with the file as it is on the server. ${upText}` })) return;
      await send(err, "post", `${base}/up`, { hash: file.hash });
    });
    // The job that failed may be long forgotten: the gate restarted, or somebody else saved it.
    const undo = v.undo ? button("Put the old file back", async () => {
      if (!await confirmDialog({ title: `Put the old file of ${project} back?`, confirm: "Put it back and apply",
        body: `Puts the last file that worked in place of this one and runs docker compose up -d. ${upText}` })) return;
      await send(err, "put", base, { restore: true, hash: file.hash });
    }) : null;
    function sync() {
      const changed = area.value !== saved;
      if (changed) drafts.set(key, { text: area.value, hash: file.hash });
      else drafts.delete(key);
      review.disabled = !changed;
      discard.hidden = !changed;
      redeploy.disabled = changed; // it would run without the edits
      if (undo) undo.disabled = changed;
    }
    area.addEventListener("input", sync);
    show(facts(v), undo ? h("div", { class: "callout warning" }, h("p", {}, "This file was saved here, but docker compose up has not succeeded from here since. The last file that worked is still next to it."), undo) : null,
      title("Edit"), field(file.path, area), note, err,
      h("div", { class: "form-actions" }, discard, redeploy, review));
    sync();
  }

  function showReview(v, file, saved, text, ends) {
    const err = errorBox();
    const body = apply => ({ text: ends === "\r\n" ? text.replace(/\n/g, "\r\n") : text, hash: file.hash, apply });
    show(title("Review changes"), h("div", { class: "mono small" }, file.path),
      h("pre", { class: "out diff", tabindex: "0", "aria-label": "What changes" }, onlyChanges(diffLines(saved, text)).map(([mark, line]) =>
        mark === "…" ? h("span", { class: "gap" }, `… ${line} unchanged line${line === 1 ? "" : "s"}\n`)
          : h("span", { class: mark === "+" ? "add" : mark === "-" ? "del" : null }, `${mark} ${line}\n`))),
      ends === "mixed" ? h("p", { class: "small" }, "This file mixes Windows and Unix line endings. Saving makes them all Unix line endings, also on lines not shown here.") : null,
      h("p", { class: "muted small" }, "Docker Compose checks the file first: if it does not accept it, nothing changes. The last file that worked is kept next to it, with .gate-backup added to its name. ",
        `Save and apply also runs docker compose up -d. ${upText}`),
      err, h("div", { class: "form-actions" },
        button("Back to editing", () => showFile(v)),
        button("Save", () => send(err, "put", base, body(false))),
        button("Save and apply", () => send(err, "put", base, body(true)), "primary")));
  }

  // Starts a job and shows it. What went wrong before it started shows in err.
  async function send(err, method, path, body) {
    err.replaceChildren();
    try {
      showJob(await on[method](path, body), { method, path, body });
    } catch (e) {
      if (signedOut(e)) return;
      if (!(e instanceof ApiError)) {
        err.replaceChildren(`${noAnswer}, and may have started this all the same. `, h("button", { class: "sm", type: "button", onclick: e => busy(e.currentTarget, load) }, "Open it again"));
        return;
      }
      err.replaceChildren(e.message, " ", e.body?.job ? h("button", { class: "sm", type: "button", onclick: () => showJob(e.body.job) }, "Show that job")
        : e.body?.changed ? h("button", { class: "sm", type: "button", onclick: e => busy(e.currentTarget, load) }, "Open it again") : "");
    }
  }

  // Follows a job to its end. request is what started it, when that was in this drawer.
  function showJob(job, request) {
    const status = h("span", { role: "status" }, stateBadge(job));
    const msg = errorBox(), next = h("div", { class: "form-actions" });
    const pre = h("pre", { class: "out logs", tabindex: "0", "aria-label": "Log" });
    show(h("div", { class: "row" }, title(actionText[job.action] || job.action), status), msg, next, pre);
    if (closed) return;

    const paint = j => {
      const text = stripAnsi(j.log || "");
      if (pre.textContent !== text) {
        const atEnd = pre.scrollHeight - pre.scrollTop - pre.clientHeight < 40;
        pre.textContent = text;
        if (atEnd) pre.scrollTop = pre.scrollHeight;
      }
      if (j.state === "running") { msg.textContent = ""; return; }
      stop();
      status.replaceChildren(stateBadge(j));
      msg.textContent = j.message || "";
      // The new text is in place now, also when starting it failed.
      const inPlace = j.state === "succeeded" || j.reason === "up";
      if (inPlace && request?.body.text !== undefined) drafts.delete(key);
      next.replaceChildren(...[
        j.reason === "unset" && request ? button("Continue without these values", () => send(msg, request.method, request.path, { ...request.body, allowUnset: true })) : null,
        button("Back to the file", load, "primary"),
      ].filter(Boolean));
      if (j.reason === "up") offerUndo();
    };
    // The way back, when the file on the server is still one that was saved here and never
    // started. It goes with that file's hash: should it change until the press, the server refuses.
    async function offerUndo() {
      try {
        const v = await on.get(base);
        if (!v.undo || v.locked) return;
        const hash = v.files[0].hash;
        next.prepend(button("Put the old file back and apply it", () => send(msg, "put", base, { restore: true, hash })));
      } catch (e) { msg.append(` Cannot tell whether the old file can be put back: ${e.message}`); }
    }
    stop = poll(async () => {
      try { paint(await on.get(`/compose/jobs/${encodeURIComponent(job.id)}`)); }
      catch (e) {
        if (signedOut(e)) return;
        msg.textContent = e instanceof ApiError ? e.message : `${noAnswer}: still trying.`;
        if (e.status !== 404) return; // out of reach for a moment: go on asking
        stop();
        status.replaceChildren(badge("idle", "Unknown"));
        next.replaceChildren(button("Back to the file", load, "primary"));
      }
    }, 1500);
  }

  load();
}

const stateBadge = j => j.state === "running" ? badge("warning", "Running") : j.state === "succeeded" ? badge("good", "Succeeded") : badge("critical", "Failed");
