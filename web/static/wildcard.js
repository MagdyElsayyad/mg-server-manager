import { h } from "./dom.js";
import { ApiError, toast, busy, confirmDialog, field, check } from "./lib.js";

const TOKENS_URL = "https://dash.cloudflare.com/profile/api-tokens";

// The part of the domain form that proves ownership through DNS, with the Cloudflare
// token it needs. on is the API of the server the domain is on, checked whether the
// domain uses it now, and names returns the names in the form.
export function dnsProof(on, checked, names) {
  const box = h("input", { type: "checkbox", checked });
  const panel = h("div", { class: "stack", hidden: !checked });
  const status = h("p", { class: "muted small", role: "status" }, "Loading…");
  const err = h("div", { class: "error-text", role: "alert" });
  const token = h("input", { type: "password", autocomplete: "new-password", spellcheck: "false" });
  const save = h("button", { type: "button", onclick: () => token.value.trim() ? busy(save, saved).then(refocus) : (err.textContent = "Paste the token first.", token.focus()) }, "Check and save token");
  const replace = h("button", { type: "button", onclick: () => { entry(true); token.focus(); } }, "Replace token");
  const remove = h("button", { class: "danger", type: "button", onclick: () => busy(remove, forget).then(refocus) }, "Remove token");
  const enter = h("div", { class: "stack" },
    h("p", { class: "muted small" }, "In Cloudflare, open ",
      h("a", { href: TOKENS_URL, target: "_blank", rel: "noopener noreferrer" }, "API tokens"),
      " and create a token with the permissions Zone > Zone > Read and Zone > DNS > Edit, limited to the zones of this server's domains. Whoever has the token can change that zone's DNS."),
    field("Cloudflare API token", token, "saved on this server, never shown again"),
    h("div", { class: "row" }, save));
  const kept = h("div", { class: "row" }, replace, remove);
  panel.append(status, kept, enter, err);

  function entry(show) {
    enter.hidden = !show;
    if (!show) token.value = "";
  }
  // What was just used may be hidden now, and the keyboard would start again at the top.
  const refocus = () => (enter.hidden ? replace : token).focus();
  function show(configured, zones) {
    kept.hidden = !configured;
    entry(!configured);
    status.textContent = !configured ? "No Cloudflare token is saved on this server yet."
      : zones ? `Token saved. It can prove names in: ${zones.slice(0, 10).join(", ")}${zones.length > 10 ? ` and ${zones.length - 10} more` : ""}.`
        : "A Cloudflare token is saved on this server. All its domains that use DNS share it.";
  }

  kept.hidden = enter.hidden = true;
  on.get("/dns").then(r => show(r.configured), e => {
    if (!(e instanceof ApiError) || e.status !== 404) { status.textContent = `Could not read the DNS access: ${e.message}. Close this form and open it again.`; return; }
    box.checked = false; box.disabled = true; panel.hidden = false;
    status.textContent = "This server's agent is too old for this: update it on the Servers page.";
  });
  box.addEventListener("change", () => { panel.hidden = !box.checked; });
  // Enter would send the whole form.
  token.addEventListener("keydown", e => { if (e.key === "Enter") { e.preventDefault(); save.click(); } });

  // Saves a token that was typed. False when it was refused, and once when it leaves other
  // domains out: the form closes after a save, and the warning would go with it.
  async function saved() {
    err.textContent = "";
    const value = token.value.trim();
    if (!box.checked || enter.hidden || !value) return true;
    try {
      const r = await on.put("/dns", { token: value, names: names() });
      show(true, r.zones);
      if (!r.missing?.length) return true;
      err.textContent = `The token is saved, but it cannot renew these other domains, whose zones it does not see: ${r.missing.join(", ")}. Replace it with one that covers them too, or save the domain to go on.`;
      return false;
    } catch (e) {
      err.textContent = e.message;
      token.focus();
      return false;
    }
  }

  async function forget() {
    if (!await confirmDialog({ title: "Remove the Cloudflare token?", confirm: "Remove token", danger: true,
      body: "Domains on this server that use DNS keep their certificates until they expire, but cannot renew them. To make the token useless everywhere, also delete it in Cloudflare." })) return;
    err.textContent = "";
    try { await on.del("/dns"); show(false); toast("Cloudflare token removed"); } catch (e) { err.textContent = e.message; }
  }

  return {
    el: h("div", { class: "stack" },
      check("Prove ownership through DNS", box, "Needed for wildcard names such as *.example.com. Also works when port 80 is not reachable or the domain is behind Cloudflare's proxy. Only for domains whose DNS is at Cloudflare."),
      panel),
    checked: () => box.checked,
    saved,
  };
}
