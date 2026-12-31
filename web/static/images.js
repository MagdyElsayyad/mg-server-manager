import { h } from "./dom.js";
import { nodeOf, current, ApiError, ago, badge, busy, fail, poll } from "./lib.js";

// ---- Image updates on the Containers page: which containers run an old image ------

const clock = iso => new Date(iso).toLocaleString(undefined, { weekday: "short", hour: "2-digit", minute: "2-digit" });

const count = v => Object.values(v.containers).filter(u => u.state).length;

// What to do about one container, for the badge's title.
function howTo(c, u) {
  const what = u.state === "downloaded"
    ? `A newer image for ${u.image} is already downloaded, but this container still runs the old one.`
    : `The tag ${u.image} points to a newer image.`;
  if (c.self) return `${what} Update it on the Servers page.`;
  if (!c.project) return `${what} ${u.state === "downloaded" ? "Create" : "Pull the image, then create"} the container again with the same settings.`;
  return `${what} Run ${u.state === "downloaded" ? "" : "docker compose pull && "}docker compose up -d in the project's folder.`;
}

// imageUpdates() returns { el, mark }: el is the button with its result, mark(c) the
// badge of one container. The badges fill in by themselves when an answer comes.
export function imageUpdates() {
  const server = nodeOf(current.id); // stays with this server when the page changes
  let view = null, loading = false, outdated = false, asked = false, stop = null, started = 0;
  const marks = new Map(); // container ID -> [container, its badge's place]

  const status = h("span", { class: "muted small", role: "status" });
  const btn = h("button", { type: "button", class: "sm", onclick: e => busy(e.currentTarget, async () => {
    try { const v = await server.post("/images/check"); started++; show(v); } catch (err) { fail(err); }
  }) }, "Check for image updates");
  const how = h("div", { class: "small" });
  const failedHead = h("summary", {});
  const failedList = h("div", { class: "stack muted" });
  failedList.style.marginTop = "8px"; // clear of the focus ring
  const failedBox = h("details", { class: "small", hidden: true }, failedHead, failedList);
  const el = h("div", { class: "stack", hidden: true }, h("div", { class: "row" }, btn, status), how, failedBox);

  function fill(c, place) {
    const u = view?.containers[c.id];
    if (!u?.state) { place.replaceChildren(); return; }
    const b = badge("warning", u.state === "downloaded" ? "Newer image downloaded" : "Update available");
    b.title = howTo(c, u);
    // Docker shows an ID instead of the name once the tag names the newer image.
    place.replaceChildren(c.image.startsWith("sha256:") ? ` (${u.image}) ` : " ", b);
  }

  // Also written again as time passes. A screen reader then stays silent.
  function say(v, live) {
    const text = v.running ? (v.total ? `Checking ${v.done} of ${v.total}…` : "Checking…")
      : v.error ? `The check failed: ${v.error}` : v.checked ? `Checked ${ago(v.checked)}${count(v) || v.failed.length ? "" : ": no newer images"}` : "Not checked yet";
    if (text === status.textContent) return;
    status.setAttribute("aria-live", live ? "polite" : "off");
    status.textContent = text;
  }

  function show(v) {
    view = v;
    el.hidden = false;
    btn.disabled = v.running;
    say(v, true);
    const n = count(v);
    how.replaceChildren(...(n ? [`${n} container${n === 1 ? " runs" : "s run"} an older image than ${n === 1 ? "its tag points" : "their tags point"} to. For a compose project, run `,
      h("code", {}, "docker compose pull && docker compose up -d"), " in its folder on the server. Any other container has to be created again from the new image. The gate itself does not pull or restart anything."] : []));
    how.hidden = !n;
    failedBox.hidden = !v.failed.length;
    failedHead.textContent = `${v.failed.length} image${v.failed.length === 1 ? "" : "s"} could not be checked`;
    failedList.replaceChildren(...v.failed.map(f => h("div", {}, h("span", { class: "mono" }, f.image), `: ${f.reason}${f.until ? `, until ${clock(f.until)}` : ""}`)));
    for (const [c, place] of marks.values()) fill(c, place);
    if (v.running) stop ||= poll(tick, 2000);
    else { stop?.(); stop = null; }
  }

  function tick() {
    if (el.isConnected) return refresh();
    stop?.(); // the page was closed
    stop = null;
  }

  async function refresh() {
    if (loading || outdated) return;
    loading = true;
    try {
      const n = started;
      const v = await server.get("/images/updates");
      if (n !== started) return; // from before the button was pressed: it would end the poll
      show(v);
      if (view.stale && !view.running && !asked) {
        asked = true; // once per visit, also when it fails
        show(await server.post("/images/check", { auto: true }));
      }
    } catch (e) {
      if (e instanceof ApiError && e.status === 404) outdated = true; // an older agent: leave it all out
      else console.warn(e);
    } finally { loading = false; }
  }

  function mark(c) {
    const known = marks.get(c.id)?.[0];
    const place = h("span", {});
    marks.set(c.id, [c, place]);
    fill(c, place);
    if (view) say(view, false); // the table is drawn again every few seconds
    // A container that was created again, or whose tag now names another image. Also the
    // way to try again when the first request failed.
    if (!view || (known ? known.image !== c.image : !view.containers[c.id])) refresh();
    return place;
  }

  refresh();
  return { el, mark };
}
