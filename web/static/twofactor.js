import { h, icon, svg } from "./dom.js";
import { api, toast, busy, badge, field } from "./lib.js";
import { qrMatrix } from "./qr.js";

// ---- Two-factor sign-in: the card in Settings, and the code field other forms use ------

const CODE_HINT = "6 digits from your authenticator app, or a recovery code";

function codeInput() {
  // Not a number field: recovery codes hold letters and share it.
  return h("input", { autocomplete: "one-time-code", autocapitalize: "off", spellcheck: "false", maxlength: "40" });
}

const errorBox = () => h("div", { class: "error-text", role: "alert" });

// Tells the code field of the backup form, below the card, whether two-factor is on.
let showCodeField = () => {};

// codeField() is a field for a form that asks for the password again. It shows while the
// card says two-factor is on. Give asked() the error of a refused request: it reports
// whether the code was the reason, and moves there.
export function codeField() {
  const input = codeInput();
  const el = field("Two-factor code", input, CODE_HINT);
  el.hidden = true;
  showCodeField = on => { el.hidden = !on; };
  return {
    el,
    get value() { return input.value.trim(); },
    clear() { input.value = ""; },
    asked(ex) {
      if (!ex.body?.needCode) return false;
      el.hidden = false;
      input.focus(); input.select();
      return true;
    },
  };
}

function qrImage(text) {
  const m = qrMatrix(text), border = 4, size = m.length + 2 * border;
  let d = "";
  m.forEach((row, y) => row.forEach((dark, x) => { if (dark) d += `M${x + border} ${y + border}h1v1h-1z`; }));
  // Black on white in both themes: many scanners cannot read the inverse.
  return svg("svg", { viewBox: `0 0 ${size} ${size}`, width: "232", height: "232", role: "img",
    "aria-label": "QR code for your authenticator app", "shape-rendering": "crispEdges" },
  svg("rect", { width: String(size), height: String(size), fill: "#fff" }), svg("path", { d, fill: "#000" }));
}

function copyButton(text, label) {
  return h("button", { class: "sm", type: "button", onclick: async () => {
    try { await navigator.clipboard.writeText(text); toast("Copied"); }
    catch { toast("Your browser blocked copying: select the text and copy it by hand", "error"); }
  } }, icon("copy"), label);
}

function download(name, text) {
  const url = URL.createObjectURL(new Blob([text], { type: "text/plain" }));
  const a = h("a", { href: url, download: name });
  document.body.append(a); a.click(); a.remove();
  setTimeout(() => URL.revokeObjectURL(url), 10000);
}

export function twoFactorCard() {
  const state = h("span", {});
  const body = h("div", { class: "form" }, h("div", { class: "muted" }, "Loading…"));
  const show = (...content) => body.replaceChildren(...content);

  // One step of the card: fields, an error of its own, Cancel and the button that sends.
  function step(intro, fields, label, send, danger) {
    const err = errorBox();
    const ok = h("button", { class: danger ? "danger solid" : "primary", type: "submit" }, label);
    const cancel = h("button", { type: "button", onclick: load }, "Cancel");
    const f = h("form", { class: "form" }, intro, fields, err, h("div", { class: "form-actions" }, cancel, ok));
    f.addEventListener("submit", e => {
      e.preventDefault(); err.textContent = "";
      busy(ok, async () => {
        try { await send(); } catch (ex) {
          err.textContent = ex.status ? ex.message : "The gate did not answer. Try again in a moment.";
          // Select what was wrong, so that typing replaces it.
          const inputs = f.querySelectorAll("input"), wrong = inputs[ex.body?.needCode ? inputs.length - 1 : 0];
          wrong.focus(); wrong.select();
        }
      });
    });
    show(f);
    f.querySelector("input").focus();
  }

  const passwordInput = () => h("input", { type: "password", autocomplete: "current-password", required: true });

  function askPassword() {
    const pw = passwordInput();
    step(h("p", {}, "Have your authenticator app ready: any app for 6-digit codes works."),
      field("Your password", pw), "Continue", async () => scan(await api.post("/api/2fa/setup", { password: pw.value })));
  }

  function scan({ secret, uri }) {
    const code = codeInput();
    code.required = true;
    let picture = null;
    try { picture = qrImage(uri); } catch { /* too long to draw: the key below works too */ }
    step([
      h("p", {}, picture ? "1. Scan this with your authenticator app." : "1. Add this key to your authenticator app."),
      picture ? h("div", {}, picture) : null,
      h("p", { class: "small" }, "No camera? ", h("a", { href: uri }, "Open it in an app on this device"), ", or type this key into the app:"),
      h("div", { class: "secret" }, secret),
      h("div", { class: "row" }, copyButton(secret, "Copy key")),
      h("p", {}, "2. Enter the code the app shows now."),
    ], field("6-digit code", code), "Turn on", async () => {
      const r = await api.post("/api/2fa/enable", { code: code.value });
      state.replaceChildren(badge("good", "On"));
      showCodeField(true);
      recovery(r.recoveryCodes, "Two-factor sign-in is on, and every other session was signed out.");
    });
  }

  function recovery(codes, done) {
    const text = codes.join("\n");
    const title = h("h3", { tabindex: "-1" }, "Save your recovery codes");
    show(h("p", { role: "status" }, done), title,
      h("p", {}, "Each one signs you in once without the app, for when the phone is lost. They are not shown again: keep them where you keep your passwords, not on that phone."),
      h("pre", { class: "out" }, text),
      h("div", { class: "row" }, copyButton(text, "Copy codes"),
        h("button", { class: "sm", type: "button", onclick: () => download("mg-server-gate-recovery-codes.txt", `MG Server Gate recovery codes for ${location.host}\n\n${text}\n`) }, icon("download"), "Download")),
      h("div", { class: "form-actions" }, h("button", { class: "primary", type: "button", onclick: load }, "I saved them")));
    title.focus();
  }

  function confirmStep(intro, label, path, then, danger) {
    const pw = passwordInput(), code = codeInput();
    step(h("p", {}, intro), [field("Your password", pw), field("Two-factor code", code, CODE_HINT)], label,
      async () => then(await api.post(path, { password: pw.value, code: code.value })), danger);
  }

  function off() {
    state.replaceChildren(badge("idle", "Off"));
    show(h("p", { class: "muted" }, "Ask for a code from an app on your phone after the password. Whoever learns the password then still cannot get in."),
      h("div", { class: "form-actions" }, h("button", { class: "primary", type: "button", onclick: askPassword }, "Turn on")));
  }

  function on(left) {
    state.replaceChildren(badge("good", "On"));
    show(h("p", { class: "muted" }, "Signing in, making a backup and changing this need a code from your authenticator app."),
      left > 3 ? h("p", {}, `${left} recovery codes left.`)
        : h("div", { class: "callout warning" }, h("p", {}, `${left === 0 ? "No recovery codes" : left === 1 ? "Only 1 recovery code" : `Only ${left} recovery codes`} left. Make new ones, so a lost phone does not lock you out.`)),
      h("div", { class: "form-actions" },
        h("button", { class: "danger", type: "button", onclick: () => confirmStep("From then on the password alone signs you in.", "Turn off", "/api/2fa/disable",
          () => { toast("Two-factor sign-in is off"); return load(true); }, true) }, "Turn off"),
        h("button", { type: "button", onclick: () => confirmStep("The recovery codes you have now stop working.", "Make new codes", "/api/2fa/recovery-codes",
          r => recovery(r.recoveryCodes, "New recovery codes are ready. The old ones no longer work.")) }, "New recovery codes")));
  }

  // back: a step ended, and the button that had the focus is gone.
  async function load(back) {
    try {
      const s = await api.get("/api/session");
      if (!s.authenticated) return location.reload(); // signed out meanwhile: this is not "off"
      showCodeField(s.twoFactor);
      s.twoFactor ? on(s.recoveryLeft) : off();
      if (back) body.querySelector("button").focus();
    } catch (ex) {
      show(h("div", { class: "error-text", role: "alert" }, ex.message),
        h("div", { class: "form-actions" }, h("button", { type: "button", onclick: load }, "Try again")));
    }
  }
  load();

  return h("div", { class: "card" }, h("div", { class: "form" }, h("div", { class: "row" }, h("h2", {}, "Two-factor sign-in"), state), body));
}
