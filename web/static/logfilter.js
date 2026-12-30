import { h } from "./dom.js";
import { ApiError, stripAnsi } from "./lib.js";

const MAX_LINES = 5000; // the most a server sends, see streamLogs in internal/node
const MAX_MARKS = 5000; // highlights per draw: one letter can match a million times

// LogLines keeps the last lines of a stream that arrives in pieces of any size, plus the
// one that is still being written.
// Every line has a number that never changes, so a view knows what is new and what is gone.
export class LogLines {
  constructor(maxLines = MAX_LINES, maxChars = 16e6, maxLine = 1e5) {
    Object.assign(this, { maxLines, maxChars, maxLine, lines: [], first: 0, chars: 0, rest: "" });
  }
  get end() { return this.first + this.lines.length; }
  get tail() { return stripAnsi(this.rest); }
  get count() { return this.lines.length + (this.tail ? 1 : 0); }
  line(n) { return this.lines[n - this.first]; }

  push(text) {
    const parts = (this.rest + text).split("\n");
    const last = parts.pop();
    for (const p of parts) this.add(this.cut(p));
    this.rest = this.cut(last);
    this.trim();
  }
  // Output that never ends its line must not grow for ever: break it into lines, but
  // never inside a code. One that is still arriving at the end does not count yet.
  cut(s) {
    if (s.length <= this.maxLine) return s;
    s = stripAnsi(s);
    const code = s.search(/\x1b(\[[ -?]{0,30})?$/), end = code < 0 ? s.length : code;
    let at = 0;
    for (; end - at > this.maxLine; at += this.maxLine) this.add(s.slice(at, at + this.maxLine));
    return s.slice(at);
  }
  // Codes are removed from whole lines: one can arrive in two pieces.
  add(s) {
    s = stripAnsi(s);
    this.lines.push(s);
    this.chars += s.length;
  }
  trim() {
    let n = 0;
    while (this.lines.length - n > this.maxLines || this.chars > this.maxChars) this.chars -= this.lines[n++].length;
    this.lines.splice(0, n);
    this.first += n;
  }
}

// matcher finds text as typed, in any case. It is a RegExp because the positions in a
// lower-cased copy can differ from those in the line ("İ" becomes two characters).
export const matcher = text => (text ? new RegExp(text.replace(/[\\^$.*+?()[\]{}|/]/g, "\\$&"), "giu") : null);

// pieces cuts a line at its first max matches: every second piece is a match.
export function pieces(line, re, max) {
  const out = [];
  let at = 0;
  re.lastIndex = 0;
  for (let m; out.length < 2 * max && (m = re.exec(line)); at = re.lastIndex) out.push(line.slice(at, m.index), m[0]);
  out.push(line.slice(at));
  return out;
}

export function summary(shown, total, filtered, more) {
  const lines = `${total} ${total === 1 ? "line" : "lines"}`;
  if (!filtered) return lines;
  if (shown) return `${shown} of ${lines}`;
  return `Nothing matches in the last ${lines}.${more ? ` Choose "Last ${MAX_LINES} lines" to look further back.` : ""}`;
}

// problem says what to do. The browser's own words for a lost connection are only "network error".
export function problem(e) {
  if (e.status === 401) return "You are signed out. Close this window and sign in again.";
  return e instanceof ApiError ? e.message : "The connection was lost. Close this window and open the log again.";
}

// logView is the text of a log window with its filter box. load() starts a stream, again
// when an option changed; the filter stays.
export function logView(label) {
  const search = h("input", { type: "search", placeholder: "Filter lines", "aria-label": "Filter lines", spellcheck: "false", autocomplete: "off" });
  const count = h("span", { class: "muted small" });
  const err = h("div", { class: "error-text", role: "alert", hidden: true });
  const pre = h("pre", { class: "out logs", tabindex: "0", "aria-label": label });
  search.style.width = "200px";
  pre.style.overflowAnchor = "none"; // draw() keeps the place itself

  let log = new LogLines(), re = null, asked = 0, ctrl = null, ended = false;
  let shown = []; // numbers of the lines in pre, one child each
  let open = null; // last child: the line that is still being written
  let next = 0, marks = 0, drawTimer = 0, typeTimer = 0;
  // The line the user scrolled to, null for the end of the log. A short result has nothing
  // to scroll, so this is kept from before the filter. setTop is where draw() left the view.
  let place = null, setTop = 0;
  const lineHeight = () => pre.scrollHeight / (shown.length + (open ? 1 : 0) || 1); // no line wraps

  function draw(again, typed) {
    const atEnd = pre.scrollHeight - pre.scrollTop - pre.clientHeight < 40;
    if (pre.scrollTop !== setTop) place = atEnd ? null : shown[Math.floor(pre.scrollTop / lineHeight())] ?? next;
    const stick = again ? place === null : atEnd;
    let top = pre.scrollTop, moved = false;
    if (!again && shown[0] < log.first) {
      const before = stick ? 0 : pre.scrollHeight;
      let n = 0;
      for (; shown[n] < log.first; n++) pre.firstChild.remove();
      shown.splice(0, n);
      if (!stick) { top -= before - pre.scrollHeight; moved = true; } // stay on the same lines
    }
    if (again || marks > 2 * MAX_MARKS) { // all of it: something changed, or old highlights pile up
      pre.replaceChildren();
      shown = []; open = null; next = 0; marks = 0; moved = true;
    }
    open?.remove();

    let room = MAX_MARKS;
    const hit = s => !re || s.search(re) >= 0;
    const show = s => {
      if (!re || room <= 0) return document.createTextNode(s);
      const p = pieces(s, re, room);
      room -= (p.length - 1) / 2;
      return h("span", {}, p.map((x, i) => (i % 2 ? h("mark", {}, x) : x)));
    };
    const fresh = [];
    for (next = Math.max(next, log.first); next < log.end; next++) if (hit(log.line(next))) fresh.push(next);
    const nodes = [];
    for (let i = fresh.length - 1; i >= 0; i--) nodes[i] = show(log.line(fresh[i]) + "\n"); // newest first, they need the marks most
    marks += MAX_MARKS - room;
    shown = shown.concat(fresh);
    const tail = log.tail;
    open = tail && hit(tail) ? show(tail) : null;
    pre.append(...nodes, ...(open ? [open] : []));

    if (again && !stick) { // that line, or the next one that is shown
      const i = shown.findIndex(n => n >= place);
      top = (i < 0 ? shown.length : i) * lineHeight();
    }
    if (stick) pre.scrollTop = pre.scrollHeight;
    else if (moved) pre.scrollTop = Math.max(0, top);
    setTop = pre.scrollTop;
    const total = log.count;
    // Read the count out after typing, not for every new line.
    count.setAttribute("aria-live", typed ? "polite" : "off");
    // Loading again helps only while nothing was dropped and there is room for more.
    if (!total) count.textContent = !err.hidden ? "" : ended ? "The log is empty" : "Waiting for lines…";
    else count.textContent = summary(shown.length + (open ? 1 : 0), total, !!re, total >= asked && total < MAX_LINES && !log.first);
  }
  // A busy log arrives in many small pieces: draw them together.
  const drawSoon = () => { drawTimer ||= setTimeout(() => { drawTimer = 0; draw(); }, 100); };

  const apply = () => { clearTimeout(typeTimer); re = matcher(search.value); draw(true, true); };
  search.addEventListener("input", () => { clearTimeout(typeTimer); typeTimer = setTimeout(apply, 150); });
  search.addEventListener("keydown", e => {
    if (e.key !== "Escape" || !search.value) return;
    e.preventDefault(); // the first Escape clears the box, the next one closes the window
    search.value = "";
    apply();
  });

  async function load(path, tail) {
    ctrl?.abort();
    ctrl = new AbortController();
    const { signal } = ctrl;
    log = new LogLines();
    asked = tail;
    place = null; setTop = pre.scrollTop; // a new log starts at its end
    err.hidden = true; ended = false;
    draw(true);
    try {
      const res = await fetch(path, { credentials: "same-origin", signal });
      if (!res.ok) throw new ApiError(res.status, await res.json().catch(() => ({})));
      const reader = res.body.getReader(), dec = new TextDecoder();
      for (let end = false; !end;) {
        const { value, done } = await reader.read();
        if (signal.aborted) return; // a newer load() owns the window now
        log.push(dec.decode(value, { stream: !done }));
        end = ended = done;
        drawSoon();
      }
    } catch (e) {
      if (signal.aborted) return;
      err.textContent = problem(e);
      err.hidden = false;
      drawSoon();
    }
  }
  const close = () => { ctrl?.abort(); clearTimeout(drawTimer); clearTimeout(typeTimer); };
  return { search, count, err, pre, load, close };
}
