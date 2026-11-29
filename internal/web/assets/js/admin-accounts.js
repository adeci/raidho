import { $, h, fill, copy, glyph, element, seg } from "./dom.js";
import { get, post, del } from "./api.js";
import { stamp, ms, now } from "./fmt.js";
import { stateCell, quotaCell, checkedCell, emptyRow, formatQuotaRefresh } from "./tables.js";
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
let activeLoginExpires = null;

function loginPanel(l, done, onUnauthorized) {
  cancelPanel?.();
  const panel = $("#enroll");
  const ac = new AbortController();
  const close = () => {
    ac.abort();
    if (cancelPanel === close) cancelPanel = null;
    activeLoginExpires = null;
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
    const expSpan = h("span", `, expires ${stamp(l.expires_at)}`);
    activeLoginExpires = { el: expSpan, at: l.expires_at };
    box = h("div.panel", title, links,
      h("p", "Enter this code there:"),
      h("div.secret", h("code.big", l.user_code), copyCode),
      h("p.dim", h("span.run", "waiting"), expSpan),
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
let refreshAllBusy = false;
let refreshAllClear = 0;
let lastAccountsRes = null;
let lastCtx = null;

function setRefreshAllMsg(text, tone = "", detail = "") {
  clearTimeout(refreshAllClear);
  refreshAllClear = 0;
  const msg = $("#refresh-all-msg");
  if (!msg) return;
  msg.className = "refresh-msg" + (tone ? " " + tone : "");
  msg.textContent = text;
  msg.title = detail || "";
  if (text) refreshAllClear = setTimeout(() => setRefreshAllMsg(""), 8000);
}

function renderAccountsTable(res, ctx) {
  if (!res || !ctx) return;
  const { act, status, refresh, onUnauthorized } = ctx;
  const el = $("#account-status");
  const enrolled = (a, verb) => { status(el, `${verb} ${a.alias}.`, true); refresh(true); };
  const accounts = res.accounts.filter(a => a.kind !== "static");
  fill($("#account-table"), h("table.admin-accts",
    h("thead", h("tr", h("th", "account"), h("th", "login"), h("th", "state"), h("th", "quota"), h("th.n", { title: "when quota was last observed or polled" }, "checked"), h("th", "added"), h("th"))),
    h("tbody", accounts.length ? accounts.map(a => h("tr",
      h("td.aa-name", glyph(element(a.kind)), editable(a.alias, { maxlength: 64, "aria-label": `alias of ${a.alias}` },
        v => act(el, () => post(path(a.account_id) + "/alias", { alias: v }), `Renamed to ${v}.`)), h("div.sub", a.plan || "—")),
      h("td.m.aa-login", a.label || "—"),
      stateCell(a), quotaCell(a), checkedCell(a),
      h("td.m.dim.aa-added", stamp(a.created_at)),
      h("td.aa-act", h("div.actions",
        a.state === "disabled" || a.state === "auth_error"
          ? h("button.btn.small", { type: "button", onclick: () => act(el, () => post(path(a.account_id) + "/enable"), `Enabled ${a.alias}.`) }, "enable")
          : h("button.btn.small", { type: "button", onclick: () => act(el, () => post(path(a.account_id) + "/disable"), `Disabled ${a.alias}.`) }, "disable"),
        h("button.btn.small", { type: "button", onclick: async () => {
          const l = await act(el, () => post(path(a.account_id) + "/relogin"));
          if (l) loginPanel(l, updated => enrolled(updated, "Updated"), onUnauthorized);
        } }, "re-login"),
        h("button.btn.small", { type: "button", onclick: async e => {
          const b = e.currentTarget;
          b.disabled = true;
          b.textContent = "refreshing…";
          try {
            await act(el, () => post(path(a.account_id) + "/refresh-quota"), r => (r?.skipped
              ? (r.retry_after_s > 0 ? `${a.alias} fresh · wait ${r.retry_after_s}s.` : `${a.alias} already fresh.`)
              : `Refreshed ${a.alias} quota.`));
          } finally {
            b.disabled = false;
            b.textContent = "refresh quota";
          }
        } }, "refresh quota"),
        h("button.btn.small.danger", { type: "button", onclick: () => {
          if (confirm(`Remove ${a.alias}?`)) act(el, () => del(path(a.account_id)), `Removed ${a.alias}.`);
        } }, "remove"))))) : emptyRow(7, "No accounts."))));
}

export const accountsView = {
  cancel() {
    cancelPanel?.();
    setRefreshAllMsg("");
  },
  redrawTimes(ctx) {
    if (activeLoginExpires?.el?.isConnected) {
      activeLoginExpires.el.textContent = `, expires ${stamp(activeLoginExpires.at)}`;
    }
    if (!$("#account-table form")) renderAccountsTable(lastAccountsRes, ctx || lastCtx);
  },
  async load(ctx, signal, force = false) {
    const { act, status, refresh, onUnauthorized } = ctx;
    lastCtx = ctx;
    const el = $("#account-status");
    const enrolled = (a, verb) => { status(el, `${verb} ${a.alias}.`, true); refresh(true); };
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
      $("#refresh-all-quotas").addEventListener("click", async e => {
        if (refreshAllBusy) return;
        refreshAllBusy = true;
        const btn = e.currentTarget;
        btn.disabled = true;
        btn.textContent = "Refreshing…";
        setRefreshAllMsg("");
        try {
          let formatted;
          try {
            const res = await post("/api/admin/accounts/refresh-quota");
            formatted = formatQuotaRefresh(res);
          } catch (err) {
            if (err?.status === 401) {
              onUnauthorized();
            } else {
              const msg = err?.message || "Refresh failed";
              setRefreshAllMsg(msg, "error");
              status(el, msg, false);
            }
            return;
          }
          const { text, tone, ok, detail } = formatted;
          setRefreshAllMsg(text, tone, detail);
          if (!ok) status(el, detail ? `${text}: ${detail.replace(/\n/g, "; ")}` : text, false);
          else status(el, "", true);
          try { await refresh(true); } catch {}
        } finally {
          refreshAllBusy = false;
          btn.disabled = false;
          btn.textContent = "Refresh all quotas";
        }
      });
    }
    if (!force && $("#account-table form")) return null;
    const res = await get("/api/admin/accounts", { signal });
    if (signal?.aborted) return null;
    lastAccountsRes = res;
    renderAccountsTable(res, ctx);
    return res;
  },
};
