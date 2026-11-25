import { $, h, fill, copy, glyph, element, seg } from "./dom.js";
import { get, post, del } from "./api.js";
import { stamp, ms, now } from "./fmt.js";
import { stateCell, quotaCell, checkedCell, emptyRow } from "./tables.js";
import { editable } from "./admin-keys.js";

const path = id => `/api/admin/accounts/${id}`;
const NAMES = { claude: "Claude", codex: "ChatGPT", grok: "Grok" };

function sleep(t, signal) {
  return new Promise((resolve, reject) => {
    if (signal?.aborted) return reject(new DOMException("aborted", "AbortError"));
    const onAbort = () => { clearTimeout(id); reject(new DOMException("aborted", "AbortError")); };
    const id = setTimeout(() => { signal?.removeEventListener("abort", onAbort); resolve(); }, t);
    signal?.addEventListener("abort", onAbort, { once: true });
  });
}

// The server holds the request open until the admin approves. Proxies may cut
// it short, so ask again until the login is approved, refused or expired.
async function finishDevice(l, signal) {
  for (;;) {
    try {
      return await post(`/api/admin/logins/${l.login_id}`, { code: "" }, { signal });
    } catch (e) {
      if (e?.name === "AbortError" || signal?.aborted) throw e;
      if (![0, 409, 504].includes(e.status) || ms(l.expires_at) < now()) throw e;
      await sleep(2000, signal);
    }
  }
}

let cancelPanel = null;

function loginPanel(l, done, onUnauthorized) {
  cancelPanel?.();
  const panel = $("#enroll");
  const ac = new AbortController();
  const close = () => {
    ac.abort();
    if (cancelPanel === close) cancelPanel = null;
    fill(panel);
  };
  cancelPanel = close;
  const msg = h("p.status", { role: "status" });
  const copyBtn = h("button.btn", { type: "button", onclick: () => copy(l.url, copyBtn) }, "Copy link");
  const links = h("div.form", h("a.btn.primary", { href: l.url, target: "_blank", rel: "noopener noreferrer" }, "Open login page"), copyBtn);
  const title = h("h3", "Log in to ", NAMES[l.kind] || l.kind);
  const finished = res => {
    if (ac.signal.aborted) return;
    close();
    done(res.account);
  };
  const failed = e => {
    if (e?.name === "AbortError" || ac.signal.aborted) return;
    if (e?.status === 401) {
      close();
      onUnauthorized();
      return;
    }
    msg.className = "status error";
    msg.textContent = e.message;
  };
  let box;
  if (l.user_code) {
    const copyCode = h("button.btn", { type: "button", onclick: () => copy(l.user_code, copyCode) }, "Copy code");
    box = h("div.panel", title, links,
      h("p", "Enter this code there:"),
      h("div.secret", h("code.big", l.user_code), copyCode),
      h("p.dim", h("span.run", "waiting"), `, expires ${stamp(l.expires_at)}`),
      msg, h("button.btn", { type: "button", onclick: close }, "Cancel"));
    fill(panel, box);
    finishDevice(l, ac.signal).then(finished, failed);
    return;
  }
  const code = h("input", { name: "code", required: true, autocomplete: "off", spellcheck: "false" });
  box = h("div.panel", title, links,
    h("p", "Approve, then paste the code it shows."),
    h("form", { class: "form", onsubmit: e => {
      e.preventDefault();
      msg.className = "status";
      msg.textContent = "finishing…";
      post(`/api/admin/logins/${l.login_id}`, { code: code.value.trim() }, { signal: ac.signal }).then(finished, failed);
    } }, h("label.f.grow", "code", code), h("button.btn.primary", { type: "submit" }, "Finish"), h("button.btn", { type: "button", onclick: close }, "Cancel")),
    msg);
  fill(panel, box);
  code.focus();
}

let wired = false;
let kind = "claude";

export const accountsView = {
  cancel() { cancelPanel?.(); },
  async load({ act, status, refresh, onUnauthorized }, signal) {
    const el = $("#account-status");
    const enrolled = (a, verb) => { status(el, `${verb} ${a.alias}.`, true); refresh(); };
    if (!wired) {
      wired = true;
      $("#enroll-kind").replaceWith(seg("kind", [["claude", "Claude"], ["codex", "ChatGPT"], ["grok", "Grok"]], kind, v => { kind = v; }));
      $("#enroll-form").addEventListener("submit", async e => {
        e.preventDefault();
        const f = e.target;
        const l = await act(el, () => post("/api/admin/logins", { kind, alias: f.alias.value.trim() }));
        if (l) {
          f.alias.value = "";
          loginPanel(l, a => enrolled(a, "Added"), onUnauthorized);
        }
      });
    }
    if ($("#account-table form")) return null;
    const res = await get("/api/admin/accounts", { signal });
    if (signal?.aborted) return null;
    const accounts = res.accounts.filter(a => a.kind !== "static");
    fill($("#account-table"), h("table",
      h("thead", h("tr", h("th", "account"), h("th", "login"), h("th", "state"), h("th", "quota"), h("th.n", "checked"), h("th", "added"), h("th"))),
      h("tbody", accounts.length ? accounts.map(a => h("tr",
        h("td", glyph(element(a.kind)), editable(a.alias, { maxlength: 64, "aria-label": `alias of ${a.alias}` },
          v => act(el, () => post(path(a.account_id) + "/alias", { alias: v }), `Renamed to ${v}.`)), h("div.sub", a.plan || "—")),
        h("td.m", a.label || "—"),
        stateCell(a), quotaCell(a), checkedCell(a),
        h("td.m.dim", stamp(a.created_at)),
        h("td", h("div.actions",
          a.state === "disabled" || a.state === "auth_error"
            ? h("button.btn.small", { type: "button", onclick: () => act(el, () => post(path(a.account_id) + "/enable"), `Enabled ${a.alias}.`) }, "enable")
            : h("button.btn.small", { type: "button", onclick: () => act(el, () => post(path(a.account_id) + "/disable"), `Disabled ${a.alias}.`) }, "disable"),
          h("button.btn.small", { type: "button", onclick: async () => {
            const l = await act(el, () => post(path(a.account_id) + "/relogin"));
            if (l) loginPanel(l, updated => enrolled(updated, "Updated"), onUnauthorized);
          } }, "re-login"),
          h("button.btn.small", { type: "button", onclick: () => act(el, () => post(path(a.account_id) + "/refresh-quota"), "Quota refreshed.") }, "refresh quota"),
          h("button.btn.small.danger", { type: "button", onclick: () => {
            if (confirm(`Remove ${a.alias}?`)) act(el, () => del(path(a.account_id)), `Removed ${a.alias}.`);
          } }, "remove"))))) : emptyRow(7, "No accounts."))));
    return res;
  },
};
