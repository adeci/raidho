import { h, s, glyph, element, oauthKinds, countdown } from "./dom.js";
import { int, plural, tok, usd, money, perM, pct, ago, ms, now, hms, stamp, stampSec, dur } from "./fmt.js";

// els maps upstream names to their element. Only the accounts list tells
// which static upstreams are local servers.
const els = new Map();
export const elOf = name => els.get(name) || (oauthKinds.includes(name) ? name : "api");

// learn reports whether any element changed.
export function learn(accounts) {
  let changed = false;
  for (const a of accounts) {
    const el = element(a.kind, a.auth);
    if (els.get(a.upstream) !== el) {
      els.set(a.upstream, el);
      changed = true;
    }
  }
  return changed;
}

export const prompt = t => (t.input || 0) + (t.cache_read || 0) + (t.cache_write || 0) + (t.cache_write_long || 0);
export const cacheShare = t => (prompt(t) ? pct((t.cache_read || 0) / prompt(t)) : "—");

const STATE_CLASS = { healthy: "ok", cooling: "cool", auth_error: "bad", disabled: "off" };

export const stateSpan = a => h("span", { class: STATE_CLASS[a.state] || "off" },
  a.state === "cooling" && a.cooling_until ? countdown(a.cooling_until, "cooling ") : a.state.replace("_", " "));

export function stateCell(a) {
  const cooled = (a.model_cooldowns || []).filter(c => ms(c.until) > now());
  return h("td.ac-state", stateSpan(a),
    cooled.length ? h("div.sub", { title: cooled.map(c => `${c.model} until ${stamp(c.until)}`).join("\n") },
      cooled.length === 1 ? [`${cooled[0].model} `, countdown(cooled[0].until)] : `${cooled.length} models cooling`) : null);
}

const HOUR = 3600e3;
const STALE_MS = 30 * 60e3;
const UNIT_HRS = { m: 1 / 60, h: 1, d: 24, w: 168 };

export function windowLabel(name) {
  const txt = String(name || "");
  if (txt === "five_hour") return "5h";
  if (txt === "seven_day") return "7d";
  return txt
    .replace(/^seven_day_/, "7d_")
    .replace(/^five_hour_/, "5h_")
    .replace(/^codex_/, "")
    .replace(/_/g, " ");
}

// Strip redundant "7d " inside the clock's 7d column while keeping "5h " distinct.
export function shortWinTag(name) {
  return windowLabel(name).replace(/^7d /, "");
}

export function formatQuotaRefresh(res) {
  const refreshed = Array.isArray(res?.refreshed) ? res.refreshed : [];
  const skipped = Array.isArray(res?.skipped) ? res.skipped : [];
  const errs = res?.errors && typeof res.errors === "object" ? Object.entries(res.errors) : [];
  const retry = Number(res?.retry_after_s) || 0;
  const detail = errs.map(([k, v]) => `${k}: ${v}`).join("\n");
  const clip = txt => (txt.length > 48 ? txt.slice(0, 47) + "…" : txt);

  if (errs.length) {
    const parts = [];
    if (refreshed.length) parts.push(`Refreshed ${refreshed.length}`);
    parts.push(errs.length === 1 ? `1 failed (${errs[0][0]}: ${clip(String(errs[0][1]))})` : `${errs.length} failed`);
    if (skipped.length) parts.push(`${skipped.length} fresh`);
    return { text: parts.join(" · "), tone: "error", ok: false, detail };
  }
  if (refreshed.length) {
    const parts = [`Refreshed ${refreshed.length}`];
    if (skipped.length) parts.push(`${skipped.length} fresh`);
    return { text: parts.join(" · "), tone: "ok", ok: true, detail: "" };
  }
  if (skipped.length) {
    return { text: retry > 0 ? `Fresh · wait ${retry}s` : "Already fresh", tone: "dim", ok: true, detail: "" };
  }
  return { text: "No OAuth accounts", tone: "dim", ok: true, detail: "" };
}

// windowNow reads a quota window as of now: once its reset time has passed it
// is reset, so full, until the server reads the quota again.
export const windowNow = w => (w.resets_at && ms(w.resets_at) <= now() ? { ...w, used: 0, status: "", reset: true } : w);

export function windowHours(w, t0 = now()) {
  if (w.name === "month") return 30 * 24;
  if (w.name === "secondary" || w.name === "seven_day") return 7 * 24;
  if (w.name === "primary" || w.name === "five_hour") return 5;
  const m = /^(\d+)([mhdw])$/.exec(w.name);
  if (m) return Number(m[1]) * UNIT_HRS[m[2]];
  return w.resets_at ? Math.max(0, (ms(w.resets_at) - t0) / HOUR) : 0;
}

export function splitWindows(ws, t0 = now()) {
  const shared = ws.filter(w => w.shared);
  const scoped = ws.filter(w => !w.shared);
  const byLen = [...shared].sort((x, y) => windowHours(x, t0) - windowHours(y, t0));
  let shortWin = null;
  let longWin = null;
  const extraShared = [];
  for (const w of byLen) {
    const hrs = windowHours(w, t0);
    if (!shortWin && hrs <= 24 && w.name !== "7d" && w.name !== "seven_day" && w.name !== "secondary" && w.name !== "month") {
      shortWin = w;
    } else if (!longWin) {
      longWin = w;
    } else {
      extraShared.push(w);
    }
  }
  return { shortWin, longWin, extraWins: [...extraShared, ...scoped] };
}

export function windowLevel(w) {
  const left = Math.max(0, 1 - w.used);
  const pctLeft = Math.round(left * 100);
  if (pctLeft <= 10 || w.status === "rejected") return "out";
  if (pctLeft <= 30 || w.status === "allowed_warning") return "low";
  return null;
}

// resetsIn counts down to a window's reset; past it, the window reads "reset"
// until the next reading.
export const resetsIn = w => (w.reset
  ? h("span", { title: `reset ${stamp(w.resets_at)}, not read since` }, "reset")
  : w.resets_at ? countdown(w.resets_at, "", "reset") : null);

function meter(raw, slotCls = null) {
  const w = windowNow(raw);
  const left = Math.max(0, 1 - w.used);
  const level = windowLevel(w);
  const pctCls = level === "out" ? "bad" : level === "low" ? "warn" : null;
  const lbl = windowLabel(w.name);
  const title = w.reset ? `${w.name}: reset ${stamp(w.resets_at)}, not read since`
    : `${w.name}: ${pct(w.used)} used${w.resets_at ? ", resets " + stamp(w.resets_at) : ""}${w.status ? ", " + w.status : ""}`;
  return h("div.q", { class: slotCls, title },
    h("div.t",
      h("span.q-lbl", h("i", lbl), h("b", { class: pctCls }, pct(left))),
      resetsIn(w) || null),
    h("div.bar", h("i", { class: level, style: { width: (left * 100).toFixed(1) + "%" } })));
}

export function quotaCell(a) {
  const q = a.quota;
  if (!q?.windows?.length) return h("td.dim.ac-quota.ac-quota-empty", "—");
  const t0 = now();
  const ws = q.windows.map(windowNow);
  const { shortWin, longWin, extraWins } = splitWindows(ws, t0);
  const notes = Object.entries(q.notes || {}).map(([k, v]) => `${k}: ${v}`).join("\n");
  const obsAt = q.observed_at || q.polled_at;
  const slots = [
    shortWin ? meter(shortWin, "q-slot") : h("div.q.q-slot.q-empty", { "aria-hidden": "true" }, h("span.dim", "—")),
    longWin ? meter(longWin, "q-slot") : h("div.q.q-slot.q-empty", { "aria-hidden": "true" }, h("span.dim", "—")),
    ...extraWins.map(w => meter(w, "q-extra")),
  ];
  return h("td.ac-quota", { title: notes || null },
    h("div.qs", { class: obsAt && t0 - ms(obsAt) > STALE_MS ? "stale" : null }, slots));
}

export function checkedCell(a) {
  const q = a.quota;
  const obsAt = q?.observed_at || q?.polled_at || "";
  if (a.kind === "static" || !obsAt) return h("td.n.dim.ac-checked.ac-checked-empty", "—");
  const stale = now() - ms(obsAt) > STALE_MS;
  const lines = [];
  if (q.observed_at) lines.push(`observed ${stampSec(q.observed_at)}`);
  if (q.polled_at) lines.push(`polled ${stampSec(q.polled_at)}`);
  return h("td.n.ac-checked", { class: stale ? "warn" : "dim", title: lines.join("\n") || null }, `updated ${ago(obsAt)}`);
}

export const keyCell = k => h("td.m.k-name",
  h("div.k-name-wrap",
    k.color ? h("i.k-dot", { style: { background: k.color }, title: `color ${k.color}` }) : null,
    h("span.k-label", k.name)),
  k.revoked_at ? h("div.sub", "revoked " + stamp(k.revoked_at)) : null);

export const emptyRow = (cols, text) => h("tr", h("td.empty", { colspan: cols }, text));

// costCell takes ledger totals; a row without attempts gets a dash, not $0.
export function costCell(t, cls = null) {
  if (!t.attempts) return h("td.n.dim", { class: cls }, "—");
  const text = money(t.cost_micros, t.unpriced);
  return h("td.n", { class: cls }, h("span", { class: text === "—" ? "dim" : "cost" }, text),
    t.unpriced ? h("div.unpriced", { title: "no price; not in the total" }, `${int(t.unpriced)} unpriced`) : null);
}

function accountName(a) {
  const el = element(a.kind, a.auth);
  const sub = a.kind === "static" ? (el === "local" ? "local server" : "API key") : a.plan || "";
  return h("td.ac-name", glyph(el), a.alias, sub ? h("div.sub", sub) : null);
}

export function accountsTable(list) {
  return h("table.accts",
    h("thead", h("tr",
      h("th", "account"), h("th", "state"), h("th.n", "live"),
      h("th.n", { title: "sessions bound here (24 h)" }, "sess"),
      h("th", "quota"),
      h("th.n", { title: "when quota was last observed or polled" }, "checked"),
      h("th.n", "month attempts"), h("th.n", { title: "incl. cache" }, "month in / out"), h("th.n", "month cost"))),
    h("tbody", list.length ? list.map(a => h("tr",
      accountName(a), stateCell(a), h("td.n.ac-live", int(a.in_flight)), h("td.n.ac-sess", int(a.sessions)), quotaCell(a), checkedCell(a),
      h("td.n.ac-mreq", int(a.month.attempts)), h("td.n.ac-mio", `${tok(prompt(a.month))} / ${tok(a.month.output)}`),
      costCell(a.month, "ac-cost"))) : emptyRow(9, "No accounts.")));
}

// A price is null when no source has one; four zero rates are free.
const isFree = m => !!(m.price && !m.price.input && !m.price.output && !m.price.cache_read && !m.price.cache_write);

function rates(m, a, b) {
  const p = m.price;
  if (!p) return "—";
  return isFree(m) ? "free" : `${perM(p[a])} / ${perM(p[b])}`;
}

function priceCell(m, cls) {
  if (!m.price) return h("td.n.dim", { class: cls }, "—");
  if (isFree(m)) return h("td.n", { class: cls }, h("span.tag.free", "free"));
  return h("td.n", { class: cls }, `${perM(m.price.input)} / ${perM(m.price.output)}`);
}

export const releaseDate = m => String(m?.created_at || m?.released || "").slice(0, 10);

function cmpModelRelease(a, b) {
  const hid = Number(!!a.hidden) - Number(!!b.hidden);
  if (hid) return hid;
  const da = releaseDate(a);
  const db = releaseDate(b);
  if (da && db) {
    const c = db.localeCompare(da);
    if (c) return c;
  } else if (da || db) {
    return da ? -1 : 1;
  }
  return String(a.id || "").localeCompare(String(b.id || ""));
}

// listed puts the models an upstream serves but keeps out of its own model
// list last, sorting both parts newest release date first.
export const listed = models => [...models].sort(cmpModelRelease);

export const shortModelId = m => (m.id.startsWith(m.upstream + "/") ? m.id.slice(m.upstream.length + 1) : m.id);

const MODEL_HEAD = {
  full: [
    ["model", "m-id"],
    ["name", "opt m-name"],
    ["released", "m-rel"],
    ["context", "n m-ctx", "context window"],
    ["max out", "n m-out", "max output tokens"],
    ["in / out $/M", "n m-price", "input / output USD per 1M tokens"],
    ["cache r / w", "n m-cache", "cache read / write USD per 1M tokens"],
    ["req", "n m-req", "requests today"],
    ["today", "n m-cost", "API-equivalent cost today"],
  ],
  prov: [["model", "m-id"], ["released", "m-rel"], ["context", "n m-ctx", "context window"], ["in / out $/M", "n m-price", "input / output USD per 1M tokens"], ["req today", "n m-req", "requests today"], ["today", "n m-cost", "API-equivalent cost today"]],
  all: [["model", "m-id"], ["formats", "m-fmt"], ["released", "m-rel"], ["context", "n m-ctx", "context window"], ["in / out $/M", "n m-price", "input / output USD per 1M tokens"], ["req today", "n m-req", "requests today"], ["today", "n m-cost", "API-equivalent cost today"]],
};
const modelHead = cols => h("thead", h("tr", cols.map(c => (Array.isArray(c) ? h("th", { class: c[1], title: c[2] || null }, c[0]) : h("th", c)))));

function modelId(m, short, withGlyph = false) {
  const text = short ? shortModelId(m) : m.id;
  if (!withGlyph && !m.hidden) return text;
  return h("div.id",
    withGlyph ? glyph(elOf(m.upstream)) : null,
    h("span", text),
    m.hidden ? h("span.tag", { title: "served, but left out of the upstream's own model list" }, "hidden") : null);
}

// named is a model's display name where it says more than its id.
const named = m => (m.display_name && m.display_name !== m.id && !m.id.endsWith("/" + m.display_name) ? m.display_name : "");

// An upstream's models all come in the same formats.
export const formatsOf = models => [...new Set(models.flatMap(m => m.formats || []))].join(", ");

function modelRow(m) {
  const name = named(m);
  const rel = releaseDate(m);
  const cacheTxt = rates(m, "cache_read", "cache_write");
  return h("tr", { "data-q": `${m.upstream} ${(m.formats || []).join(" ")}`, class: m.hidden ? "hid" : null },
    h("td.m.m-id", { title: m.id }, modelId(m, false)),
    h("td.dim.opt.m-name", { title: name || null }, name),
    h("td.m.m-rel", { class: rel ? null : "dim m-none" }, rel || "—"),
    h("td.n.m-ctx", { class: m.context_window ? null : "m-none" }, m.context_window ? tok(m.context_window) : "—"),
    h("td.n.m-out", { class: m.max_output_tokens ? null : "m-none" }, m.max_output_tokens ? tok(m.max_output_tokens) : "—"),
    priceCell(m, "m-price"),
    h("td.n.dim.m-cache", { class: cacheTxt === "—" ? "m-none" : null }, cacheTxt),
    h("td.n.m-req", int(m.today.requests)),
    costCell(m.today, "m-cost"));
}

// modelsTable groups the models under their upstream and its formats, newest
// release first, then the ones the upstream keeps out of its own list.
export function modelsTable(list) {
  const head = MODEL_HEAD.full;
  return h("table.grouped", modelHead(head),
    h("tbody", list.length
      ? [...Map.groupBy(list, m => m.upstream)].map(([up, models]) => [
        h("tr.group", h("th", { colspan: head.length }, glyph(elOf(up)), up, h("span", formatsOf(models)))),
        listed(models).map(modelRow)])
      : emptyRow(head.length, "No models.")));
}

export function overviewModels(models, { all = false, emptyText = "No models." } = {}) {
  const head = all ? MODEL_HEAD.all : MODEL_HEAD.prov;
  return h("table", modelHead(head),
    h("tbody", models.length
      ? models.map(m => {
        const fmts = (m.formats || []).join(", ");
        const rel = releaseDate(m);
        const cost = costCell(m.today);
        cost.classList.add("m-cost");
        return h("tr", { class: m.hidden ? "hid" : null },
          h("td.m.m-id", { title: m.id }, modelId(m, !all, all)),
          all ? h("td.dim.m-fmt", { title: fmts || null }, fmts || "—") : null,
          h("td.m.m-rel", { class: rel ? null : "dim" }, rel || "—"),
          h("td.n.m-ctx", m.context_window ? tok(m.context_window) : "—"),
          priceCell(m, "m-price"),
          h("td.n.m-req", int(m.today.requests)),
          cost);
      })
      : emptyRow(head.length, emptyText)));
}

export const allowText = allow => {
  if (!allow?.length || (allow.length === 1 && allow[0] === "*")) return "all";
  if (allow.length === 1 && allow[0] === "!*") return "none";
  return allow.join(", ");
};

// keyLabels matches the ledger's keyNameExpr: a revoked key whose name is
// shared with another key carries its row id so usage filters stay unambiguous.
export function keyLabels(list) {
  const counts = new Map();
  for (const k of list) counts.set(k.name, (counts.get(k.name) || 0) + 1);
  return new Map(list.map(k => [k.id, k.revoked_at && counts.get(k.name) > 1 ? `${k.name} (#${k.id})` : k.name]));
}

export function revokedDrawer(count, content, { open = false, onToggle } = {}) {
  return h("details.revoked-drawer", { open, ontoggle: onToggle ? e => onToggle(e.currentTarget.open) : null },
    h("summary", `Revoked keys (${int(count)})`),
    content);
}

function keysHead() {
  return h("thead", h("tr", h("th", "key"), h("th", "models"), h("th.n", "live / cap"), h("th", "created"), h("th", "last seen"),
    h("th.n", "req today"), h("th.n", "today"), h("th.n", "req month"), h("th.n", "month")));
}

function keysRows(list) {
  return list.map(k => {
    const allow = allowText(k.allow);
    return h("tr", { class: k.revoked_at ? "gone" : null },
      keyCell(k), h("td.m.dim.allow-col.k-allow", { title: allow }, allow),
      h("td.n.k-cap", `${int(k.in_flight)} / ${int(k.inflight_cap)}`), h("td.m.dim.k-created", stamp(k.created_at)),
      h("td.m.dim.k-used", { title: k.last_used_at ? stamp(k.last_used_at) : "never used" }, ago(k.last_used_at)),
      h("td.n.k-treq", int(k.today.requests)), costCell(k.today, "k-tcost"),
      h("td.n.k-mreq", int(k.month.requests)), costCell(k.month, "k-mcost"));
  });
}

export function keysTable(list, { revokedOpen = false, onToggleRevoked } = {}) {
  const active = list.filter(k => !k.revoked_at);
  const revoked = list.filter(k => k.revoked_at);
  const main = h("table.keys-tbl", keysHead(), h("tbody", active.length ? keysRows(active) : emptyRow(9, revoked.length ? "No active keys." : "No keys.")));
  if (!revoked.length) return main;
  return [main, revokedDrawer(revoked.length, h("table.keys-tbl", keysHead(), h("tbody", keysRows(revoked))), { open: revokedOpen, onToggle: onToggleRevoked })];
}

export function usageTable(groups, total, by, onPick) {
  const pickable = g => onPick && !g.label.startsWith("(");
  const row = (g, foot) => h("tr", { class: !foot && pickable(g) ? "click" : null, onclick: !foot && pickable(g) ? () => onPick(g) : null },
    h("td.m.ug-name", foot ? "total" : g.label), h("td.n.ug-req", int(g.requests)), h("td.n.ug-att", int(g.attempts)), h("td.n.ug-sess", int(g.sessions)),
    h("td.n.ug-in", tok(g.input)), h("td.n.dim.ug-cache", `${tok(g.cache_read)} / ${tok(g.cache_write + g.cache_write_long)}`), h("td.n.ug-out", tok(g.output)),
    h("td.n.ug-fail", { class: g.failed ? "bad" : "dim" }, int(g.failed)), costCell(g, "ug-cost"));
  return h("table.usage-groups",
    h("thead", h("tr", h("th", by), h("th.n", "requests"), h("th.n", { title: "incl. failovers" }, "attempts"),
      h("th.n", "sessions"), h("th.n", { title: "excl. cache" }, "in"), h("th.n", "cache r / w"),
      h("th.n", { title: "incl. reasoning" }, "out"), h("th.n", "failed"), h("th.n", "cost"))),
    h("tbody", groups.length ? groups.map(g => row(g)) : emptyRow(9, "No requests.")),
    groups.length ? h("tfoot", row(total, true)) : null);
}

const OUTCOME_CLASS = { completed: "ok", client_closed: "dim", probe: "probe", incomplete: "cool", truncated: "cool" };

export function scrubBadge(hits, blocked = false) {
  const n = Number(hits) || 0;
  if (n <= 0) return null;
  const label = `${plural(n, "secret")} ${blocked ? "blocked" : "scrubbed"}`;
  return h("span.scrub-badge", { class: blocked ? "blocked" : null, title: label, "aria-label": label },
    s("svg", { viewBox: "0 0 12 12", "aria-hidden": "true" },
      s("path", { d: "M6 1.2L10.2 2.7V5.6C10.2 8.2 8.4 10 6 10.9C3.6 10 1.8 8.2 1.8 5.6V2.7Z" })),
    int(n));
}

function outcome(r) {
  const fallback = r.error_code === "client_fallback";
  const cls = fallback ? "dim" : r.status >= 400 ? "bad" : OUTCOME_CLASS[r.outcome] || "bad";
  const tip = r.outcome === "probe"
    ? "answered locally (health probe)"
    : fallback
      ? "refused locally (client fallback)"
      : r.error_code || null;
  return h("span", { class: cls, title: tip }, `${r.status || "—"} ${r.outcome}${r.error_code ? " · " + r.error_code : ""}`);
}

export function requestsTable(rows) {
  return h("table.reqs",
    h("thead", h("tr", h("th", "started"), h("th.opt", "request"), h("th", "key"), h("th.opt", "route"),
      h("th", "model"), h("th", "upstream › account"), h("th.opt", { title: "bound: the session's account · key: the key's last account · new: least busy" }, "sticky"),
      h("th", "status"), h("th.n", { title: "time to first token" }, "ttft"), h("th.n", "duration"), h("th.n", { title: "incl. cache" }, "in"),
      h("th.n", "cache"), h("th.n", "out"), h("th.n", "cost"))),
    h("tbody", rows.length ? rows.map(r => {
      const blocked = r.scrub_action === "block" || r.error_code === "secret_blocked";
      const scrubNote = r.scrub_hits > 0 ? ` · ${plural(r.scrub_hits, "secret")} ${blocked ? "blocked" : "scrubbed"}` : "";
      const statusTitle = `${r.status || "—"} ${r.outcome}${r.error_code ? " · " + r.error_code : ""}${r.tier && r.tier !== "standard" ? " · " + r.tier : ""}${scrubNote}`;
      const acc = r.upstream ? r.upstream + (r.account && r.account !== r.upstream ? " › " + r.account : "") : "router";
      const accTip = r.upstream ? acc : (r.outcome === "probe" ? "answered locally (health probe)" : r.error_code === "client_fallback" ? "refused locally (client fallback)" : "refused by the router");
      const hasTok = r.input != null || r.output != null;
      const pTok = prompt(r);
      return h("tr", { "data-q": r.request_id },
        h("td.m.dim.req-ts", { title: stamp(r.ts) }, hms(r.ts)), h("td.m.dim.opt.req-id", { title: r.request_id }, r.request_id.slice(0, 8)),
        h("td.m.req-key", { title: r.key || null }, r.key || "—"), h("td.dim.opt.req-route", r.route),
        h("td.m.req-model", { title: r.model || null }, r.model ? [r.upstream ? glyph(elOf(r.upstream)) : s("svg", { class: "el", "aria-hidden": "true" }), r.model] : "—"),
        h("td.dim.req-acc", { title: accTip }, acc), h("td.dim.opt.req-sticky", r.sticky || "—"),
        h("td.req-status", { title: statusTitle }, outcome(r), r.tier && r.tier !== "standard" ? h("span.dim", " · " + r.tier) : null, scrubBadge(r.scrub_hits, blocked)),
        h("td.n.dim.req-ttft", { class: r.ttft_ms == null ? "req-none" : null }, dur(r.ttft_ms)),
        h("td.n.dim.req-dur", dur(r.duration_ms)),
        h("td.n.req-in", { class: hasTok ? null : "req-none", title: `input ${int(r.input)} · cache read ${int(r.cache_read)} · write ${int(r.cache_write)} · long write ${int(r.cache_write_long)}` }, tok(pTok)),
        h("td.n.dim.req-cache", { class: hasTok && pTok ? null : "req-none" }, cacheShare(r)),
        h("td.n.req-out", { class: hasTok ? null : "req-none" }, tok(r.output)),
        h("td.n.req-cost", { class: r.cost_micros != null ? "cost" : "dim", title: r.cost_micros == null && hasTok ? "no price" : null }, usd(r.cost_micros)));
    }) : emptyRow(14, "No requests.")));
}
