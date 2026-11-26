import { h, s, glyph, element, oauthKinds, countdown } from "./dom.js";
import { int, plural, tok, usd, money, perM, pct, ago, ms, now, hms, stamp, dur } from "./fmt.js";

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
  return h("td", stateSpan(a),
    cooled.length ? h("div.sub", { title: cooled.map(c => `${c.model} until ${stamp(c.until)}`).join("\n") },
      cooled.length === 1 ? [`${cooled[0].model} `, countdown(cooled[0].until)] : `${cooled.length} models cooling`) : null);
}

// windowNow reads a quota window as of now: once its reset time has passed it
// is reset, so full, until the server reads the quota again.
export const windowNow = w => (w.resets_at && ms(w.resets_at) <= now() ? { ...w, used: 0, status: "", reset: true } : w);

// windowLevel reads a window as of now: "out" when it is used up or
// rejected, "low" under a quarter left or when the upstream warns, else null.
export function windowLevel(w) {
  const left = Math.max(0, 1 - w.used);
  return left <= 0 || w.status === "rejected" ? "out" : left < 0.25 || w.status === "allowed_warning" ? "low" : null;
}

// resetsIn counts down to a window's reset; past it, the window reads "reset"
// until the next reading.
export const resetsIn = w => (w.reset
  ? h("span", { title: `reset ${stamp(w.resets_at)}, not read since` }, "reset")
  : w.resets_at ? countdown(w.resets_at, "", "reset") : null);

function meter(raw) {
  const w = windowNow(raw);
  const left = Math.max(0, 1 - w.used);
  const title = w.reset ? `${w.name}: reset ${stamp(w.resets_at)}, not read since`
    : `${w.name}: ${pct(w.used)} used${w.resets_at ? ", resets " + stamp(w.resets_at) : ""}${w.status ? ", " + w.status : ""}`;
  return h("div.q", { title },
    h("div.t", h("span", h("i", w.name + " "), pct(left)), resetsIn(w) || h("span", "")),
    h("div.bar", h("i", { class: windowLevel(w), style: { width: (left * 100).toFixed(1) + "%" } })));
}

export function quotaCell(a) {
  const q = a.quota;
  if (!q?.windows?.length) return h("td.dim", "—");
  const notes = Object.entries(q.notes || {}).map(([k, v]) => `${k}: ${v}`).join("\n");
  return h("td", { title: notes || null }, h("div.qs", { class: now() - ms(q.observed_at) > 30 * 60e3 ? "stale" : null }, q.windows.map(meter)));
}

export const checkedCell = a => h("td.n.dim", a.quota?.observed_at ? ago(a.quota.observed_at) : "—");

export const keyCell = k => h("td.m", k.name, k.revoked_at ? h("div.sub", "revoked " + stamp(k.revoked_at)) : null);

export const emptyRow = (cols, text) => h("tr", h("td.empty", { colspan: cols }, text));

// costCell takes ledger totals; a row without attempts gets a dash, not $0.
export function costCell(t) {
  if (!t.attempts) return h("td.n.dim", "—");
  const text = money(t.cost_micros, t.unpriced);
  return h("td.n", h("span", { class: text === "—" ? "dim" : "cost" }, text),
    t.unpriced ? h("div.unpriced", { title: "no price; not in the total" }, `${int(t.unpriced)} unpriced`) : null);
}

function accountName(a) {
  const el = element(a.kind, a.auth);
  const sub = a.kind === "static" ? (el === "local" ? "local server" : "API key") : a.plan || "";
  return h("td", glyph(el), a.alias, sub ? h("div.sub", sub) : null);
}

export function accountsTable(list) {
  return h("table",
    h("thead", h("tr",
      h("th", "account"), h("th", "state"), h("th.n", "live"),
      h("th.n", { title: "sessions bound here (24 h)" }, "sess"),
      h("th", "quota"),
      h("th.n", "checked"),
      h("th.n", "month attempts"), h("th.n", { title: "incl. cache" }, "month in / out"), h("th.n", "month cost"))),
    h("tbody", list.length ? list.map(a => h("tr",
      accountName(a), stateCell(a), h("td.n", int(a.in_flight)), h("td.n", int(a.sessions)), quotaCell(a), checkedCell(a),
      h("td.n", int(a.month.attempts)), h("td.n", `${tok(prompt(a.month))} / ${tok(a.month.output)}`),
      costCell(a.month))) : emptyRow(9, "No accounts.")));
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

// listed puts the models an upstream serves but keeps out of its own model
// list last; both parts keep the server's order, newest first.
export const listed = models => [...models.filter(m => !m.hidden), ...models.filter(m => m.hidden)];

// shortModelId drops a redundant "<upstream>/" prefix inside a single-provider list.
export const shortModelId = m => (m.id.startsWith(m.upstream + "/") ? m.id.slice(m.upstream.length + 1) : m.id);

const MODEL_HEAD = {
  full: ["model", ["name", "opt"], "released", ["context", "n"], ["max out", "n"], ["in / out per M", "n"], ["cache r / w per M", "n"], ["req today", "n"], ["today", "n"]],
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
  return h("tr", { "data-q": `${m.upstream} ${(m.formats || []).join(" ")}`, class: m.hidden ? "hid" : null },
    h("td.m", { title: m.id }, modelId(m, false)),
    h("td.dim.opt", { title: name || null }, name),
    h("td.m", { class: m.created_at ? null : "dim" }, m.created_at ? m.created_at.slice(0, 10) : "—"),
    h("td.n", m.context_window ? tok(m.context_window) : "—"),
    h("td.n", m.max_output_tokens ? tok(m.max_output_tokens) : "—"),
    priceCell(m),
    h("td.n.dim", rates(m, "cache_read", "cache_write")),
    h("td.n", int(m.today.requests)),
    costCell(m.today));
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

// overviewModels renders the overview's full-width tabbed models table.
export function overviewModels(models, { all = false, emptyText = "No models." } = {}) {
  const head = all ? MODEL_HEAD.all : MODEL_HEAD.prov;
  return h("table", modelHead(head),
    h("tbody", models.length
      ? models.map(m => {
        const fmts = (m.formats || []).join(", ");
        const cost = costCell(m.today);
        cost.classList.add("m-cost");
        return h("tr", { class: m.hidden ? "hid" : null },
          h("td.m.m-id", { title: m.id }, modelId(m, !all, all)),
          all ? h("td.dim.m-fmt", { title: fmts || null }, fmts || "—") : null,
          h("td.m.m-rel", { class: m.created_at ? null : "dim" }, m.created_at ? m.created_at.slice(0, 10) : "—"),
          h("td.n.m-ctx", m.context_window ? tok(m.context_window) : "—"),
          priceCell(m, "m-price"),
          h("td.n.m-req", int(m.today.requests)),
          cost);
      })
      : emptyRow(head.length, emptyText)));
}

export const allowText = allow => (!allow?.length || (allow.length === 1 && allow[0] === "*") ? "all" : allow.join(", "));

// keyLabels matches the ledger's keyNameExpr: a revoked key whose name is
// shared with another key carries its row id so usage filters stay unambiguous.
export function keyLabels(list) {
  const counts = new Map();
  for (const k of list) counts.set(k.name, (counts.get(k.name) || 0) + 1);
  return new Map(list.map(k => [k.id, k.revoked_at && counts.get(k.name) > 1 ? `${k.name} (#${k.id})` : k.name]));
}

// revokedDrawer wraps revoked keys below the active keys table in a
// collapsible drawer, closed by default.
export function revokedDrawer(count, content, { open = false, onToggle } = {}) {
  return h("details.revoked-drawer", { open, ontoggle: onToggle ? e => onToggle(e.currentTarget.open) : null },
    h("summary", `Revoked keys (${int(count)})`),
    content);
}

function keysHead() {
  return h("thead", h("tr", h("th", "key"), h("th", "models"), h("th.n", "live / cap"), h("th", "created"), h("th", "last used"),
    h("th.n", "req today"), h("th.n", "today"), h("th.n", "req month"), h("th.n", "month")));
}

function keysRows(list) {
  return list.map(k => {
    const allow = allowText(k.allow);
    return h("tr", { class: k.revoked_at ? "gone" : null },
      keyCell(k), h("td.m.dim.allow-col", { title: allow }, allow),
      h("td.n", `${int(k.in_flight)} / ${int(k.inflight_cap)}`), h("td.m.dim", stamp(k.created_at)),
      h("td.m.dim", ago(k.last_used_at)),
      h("td.n", int(k.today.requests)), costCell(k.today),
      h("td.n", int(k.month.requests)), costCell(k.month));
  });
}

export function keysTable(list, { revokedOpen = false, onToggleRevoked } = {}) {
  const active = list.filter(k => !k.revoked_at);
  const revoked = list.filter(k => k.revoked_at);
  const main = h("table", keysHead(), h("tbody", active.length ? keysRows(active) : emptyRow(9, revoked.length ? "No active keys." : "No keys.")));
  if (!revoked.length) return main;
  return [main, revokedDrawer(revoked.length, h("table", keysHead(), h("tbody", keysRows(revoked))), { open: revokedOpen, onToggle: onToggleRevoked })];
}

export function keyUsageTable(list, onPick, { showRevoked = false, onToggleRevoked } = {}) {
  const labels = keyLabels(list);
  const used = list.filter(k => k.today.attempts || k.month.attempts)
    .sort((a, b) => b.today.cost_micros - a.today.cost_micros || b.today.requests - a.today.requests || b.today.attempts - a.today.attempts
      || b.month.cost_micros - a.month.cost_micros || b.month.attempts - a.month.attempts || !!a.revoked_at - !!b.revoked_at || a.name.localeCompare(b.name));
  const hiddenRevoked = used.filter(k => k.revoked_at && !k.today.attempts);
  const shown = showRevoked ? used : used.filter(k => !k.revoked_at || k.today.attempts > 0);
  const table = h("table",
    h("thead", h("tr", h("th", "key"), h("th.n", "req"), h("th.n", "sess"), h("th.n", { title: "incl. cache" }, "in"), h("th.n", "out"),
      h("th.n", "cache"), h("th.n", "today"), h("th.n", "month"))),
    h("tbody", shown.length ? shown.map(k => {
      const label = labels.get(k.id) || k.name;
      const revSub = k.revoked_at ? (label !== k.name ? `revoked · #${k.id}` : "revoked") : null;
      return h("tr", { class: k.revoked_at ? "click gone" : "click", title: k.revoked_at ? "revoked " + stamp(k.revoked_at) : null, onclick: () => onPick(k, label) },
        h("td.m", { title: k.revoked_at ? `${k.name} · revoked ${stamp(k.revoked_at)}` : k.name }, k.name, revSub ? h("div.sub", revSub) : null),
        h("td.n", int(k.today.requests)), h("td.n", int(k.today.sessions)), h("td.n", tok(prompt(k.today))), h("td.n", tok(k.today.output)),
        h("td.n.dim", cacheShare(k.today)),
        costCell(k.today), costCell(k.month));
    }) : emptyRow(8, hiddenRevoked.length ? "No usage today." : "No usage this month.")));
  if (!hiddenRevoked.length) return { table, meta: null };
  const count = plural(hiddenRevoked.length, "revoked key");
  const meta = [
    showRevoked ? `showing ${count} with no usage today · ` : `${count} with no usage today · `,
    onToggleRevoked ? [h("button.link", { type: "button", onclick: onToggleRevoked }, showRevoked ? "hide" : "show"), " · "] : null,
    h("a", { href: "#usage?by=key&since=month" }, "month history"),
  ];
  return { table, meta };
}

export function usageTable(groups, total, by, onPick) {
  const pickable = g => onPick && !g.label.startsWith("(");
  const row = (g, foot) => h("tr", { class: !foot && pickable(g) ? "click" : null, onclick: !foot && pickable(g) ? () => onPick(g) : null },
    h("td.m", foot ? "total" : g.label), h("td.n", int(g.requests)), h("td.n", int(g.attempts)), h("td.n", int(g.sessions)),
    h("td.n", tok(g.input)), h("td.n.dim", `${tok(g.cache_read)} / ${tok(g.cache_write + g.cache_write_long)}`), h("td.n", tok(g.output)),
    h("td.n", { class: g.failed ? "bad" : "dim" }, int(g.failed)), costCell(g));
  return h("table",
    h("thead", h("tr", h("th", by), h("th.n", "requests"), h("th.n", { title: "incl. failovers" }, "attempts"),
      h("th.n", "sessions"), h("th.n", { title: "excl. cache" }, "in"), h("th.n", "cache r / w"),
      h("th.n", { title: "incl. reasoning" }, "out"), h("th.n", "failed"), h("th.n", "cost"))),
    h("tbody", groups.length ? groups.map(g => row(g)) : emptyRow(9, "No requests.")),
    groups.length ? h("tfoot", row(total, true)) : null);
}

const OUTCOME_CLASS = { completed: "ok", client_closed: "dim", incomplete: "cool", truncated: "cool" };

export function outcome(r) {
  const cls = r.status >= 400 ? "bad" : OUTCOME_CLASS[r.outcome] || "bad";
  return h("span", { class: cls, title: r.error_code || null }, `${r.status || "—"} ${r.outcome}${r.error_code ? " · " + r.error_code : ""}`);
}

export function requestsTable(rows) {
  return h("table.reqs",
    h("thead", h("tr", h("th", "started"), h("th.opt", "request"), h("th", "key"), h("th.opt", "route"),
      h("th", "model"), h("th", "upstream › account"), h("th.opt", { title: "bound: the session's account · key: the key's last account · new: least busy" }, "sticky"),
      h("th", "status"), h("th.n", { title: "time to first token" }, "ttft"), h("th.n", "duration"), h("th.n", { title: "incl. cache" }, "in"),
      h("th.n", "cache"), h("th.n", "out"), h("th.n", "cost"))),
    h("tbody", rows.length ? rows.map(r => {
      const statusTitle = `${r.status || "—"} ${r.outcome}${r.error_code ? " · " + r.error_code : ""}${r.tier && r.tier !== "standard" ? " · " + r.tier : ""}`;
      const acc = r.upstream ? r.upstream + (r.account && r.account !== r.upstream ? " › " + r.account : "") : "router";
      return h("tr", { "data-q": r.request_id },
        h("td.m.dim", { title: stamp(r.ts) }, hms(r.ts)), h("td.m.dim.opt", { title: r.request_id }, r.request_id.slice(0, 8)),
        h("td.m.req-key", { title: r.key || null }, r.key || "—"), h("td.dim.opt", r.route),
        h("td.m.req-model", { title: r.model || null }, r.model ? [r.upstream ? glyph(elOf(r.upstream)) : s("svg", { class: "el", "aria-hidden": "true" }), r.model] : "—"),
        h("td.dim.req-acc", { title: acc }, acc), h("td.dim.opt", r.sticky || "—"),
        h("td.req-status", { title: statusTitle }, outcome(r), r.tier && r.tier !== "standard" ? h("span.dim", " · " + r.tier) : null),
        h("td.n.dim", dur(r.ttft_ms)), h("td.n.dim", dur(r.duration_ms)),
        h("td.n", { title: `input ${int(r.input)} · cache read ${int(r.cache_read)} · write ${int(r.cache_write)} · long write ${int(r.cache_write_long)}` }, tok(prompt(r))),
        h("td.n.dim", cacheShare(r)),
        h("td.n", tok(r.output)),
        h("td.n", { class: r.cost_micros != null ? "cost" : "dim", title: r.cost_micros == null && (r.input != null || r.output != null) ? "no price" : null }, usd(r.cost_micros)));
    }) : emptyRow(14, "No requests.")));
}
