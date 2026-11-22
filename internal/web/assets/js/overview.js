import { $, h, fill, element } from "./dom.js";
import { int, tok, money, pct, hm, ms, now } from "./fmt.js";
import { accountsTable, keyUsageTable, prompt, elOf } from "./tables.js";
import { palette, drawMinutes, legend } from "./chart.js";
import { drawClock } from "./clock.js";
import { Providers } from "./providers.js";

const unpriced = n => (n ? h("span.warn", `, ${int(n)} unpriced`) : null);
const sub = (...kids) => h("span.sub", ...kids);
const MINUTE = 60e3;
// As the ledger counts them.
const FAILED = new Set(["failed", "truncated", "upstream_error", "rejected"]);
const TOKENS = ["input", "cache_read", "cache_write", "cache_write_long", "output", "reasoning"];

// Between polls, live events move the headline and the current minute. Each
// poll becomes the base and drops the events that happened before it.
let base = null;
let pending = []; // {at, inflight, a}: a start, or the end of attempt a, at server time at
const firstEnd = new Map(); // request id → when its first attempt ended; Infinity until then

function note(a) {
  if (!(firstEnd.get(a.request_id) < Infinity)) firstEnd.set(a.request_id, a.in_flight ? Infinity : ms(a.ts) + a.duration_ms);
}

export function live(type, x, prev) {
  if (type === "snapshot") {
    [...x.recent, ...x.in_flight].forEach(note);
    // Ends missed while disconnected: whatever is not in flight now has ended.
    const running = new Set(x.in_flight.map(a => a.request_id));
    for (const [id, at] of firstEnd) if (at === Infinity && !running.has(id)) firstEnd.set(id, ms(x.now));
    return;
  }
  note(x);
  if (!base) return;
  if (type === "start" && !prev) pending.push({ at: ms(x.ts), inflight: 1 });
  if (type === "end" && (!prev || prev.in_flight)) pending.push({ at: ms(x.ts) + x.duration_ms, inflight: x.upstream ? -1 : 0, a: x });
  schedule();
}

function add(t, a) {
  t.attempts++;
  for (const k of TOKENS) t[k] += a[k] || 0;
  if (a.cost_micros != null) t.cost_micros += a.cost_micros;
  else if (a.input != null || a.output != null) t.unpriced++;
  if (FAILED.has(a.outcome)) t.failed++;
}

// shift copies the poll's minutes, rolled on so the last one holds now.
function shift(minutes) {
  const t0 = ms(minutes[0].t), n = minutes.length;
  const skip = Math.max(0, Math.floor((now() - t0) / MINUTE) - n + 1);
  return Array.from({ length: n }, (_, i) => {
    const m = minutes[i + skip];
    return m ? { ...m, attempts: { ...m.attempts } } : { t: t0 + (i + skip) * MINUTE, attempts: {}, rejected: 0, failed: 0, events: {} };
  });
}

function tally(minutes, a) {
  const m = minutes[Math.floor((ms(a.ts) - ms(minutes[0].t)) / MINUTE)];
  if (!m) return;
  if (a.upstream) m.attempts[a.upstream] = (m.attempts[a.upstream] || 0) + 1;
  else m.rejected++;
  if (FAILED.has(a.outcome)) m.failed++;
}

// current is the last poll with the pending events applied.
function current() {
  const { o, t } = base;
  const today = { ...o.today }, month = { ...o.month }, minutes = shift(o.minutes);
  let inflight = o.in_flight;
  for (const p of pending) {
    if (p.at <= t) continue;
    inflight += p.inflight;
    if (!p.a) continue;
    add(today, p.a);
    add(month, p.a);
    tally(minutes, p.a);
  }
  for (const at of firstEnd.values()) {
    if (at <= t) continue;
    today.requests++;
    month.requests++;
  }
  inflight = Math.max(0, inflight);
  const peak = inflight > o.peak_in_flight ? { peak_in_flight: inflight, peak_at: now() } : {};
  return { ...o, ...peak, in_flight: inflight, today, month, minutes };
}

const still = matchMedia("(prefers-reduced-motion: reduce)");

// ease runs a headline number to its new value.
function ease(el, to, format) {
  cancelAnimationFrame(el.frame);
  const from = el.shown ?? to;
  const show = v => {
    el.shown = v;
    el.textContent = format(v);
  };
  if (from === to || still.matches) return show(to);
  const t0 = performance.now();
  const step = t => {
    const k = Math.min(1, Math.max(0, (t - t0) / 400));
    show(k < 1 ? from + (to - from) * (1 - (1 - k) ** 3) : to);
    if (k < 1) el.frame = requestAnimationFrame(step);
  };
  el.frame = requestAnimationFrame(step);
}

function upstreams(accounts, o) {
  const seen = new Map();
  for (const a of accounts) if (!seen.has(a.upstream)) seen.set(a.upstream, element(a.kind, a.auth));
  for (const b of [...o.minutes, ...o.quarters]) for (const name of Object.keys(b.attempts)) if (!seen.has(name)) seen.set(name, elOf(name));
  return [...seen].map(([name, el]) => ({ name, el }));
}

function headline(o) {
  const t = o.today;
  fill($("#f-inflight"), int(o.in_flight));
  fill($("#c-inflight"), "in flight", sub("peak ", h("b", int(o.peak_in_flight)), o.peak_at ? ` at ${hm(o.peak_at)}` : ""));
  ease($("#f-requests"), t.requests, int);
  fill($("#c-requests"), "requests today", sub(h("b", int(t.attempts)), " attempts"));
  ease($("#f-tokens"), prompt(t) + t.output, tok);
  fill($("#c-tokens"), "tokens today", sub(h("b", pct(prompt(t) ? t.cache_read / prompt(t) : 0)), " cached"));
  ease($("#f-cost"), t.cost_micros, v => money(v, t.unpriced));
  fill($("#c-cost"), "API-equivalent today", sub(h("b", money(o.month.cost_micros, o.month.unpriced)), " this month", unpriced(t.unpriced)));
}

function draw() {
  const o = current();
  headline(o);
  const ups = upstreams(base.accounts, o);
  const colors = palette(ups);
  const max = drawMinutes($("#apm"), $("#strip"), o.minutes, colors);
  fill($("#apm-max"), "max ", h("b", int(max)), " / min");
  legend($("#apm-legend"), ups, o.minutes);
  return colors;
}

let frame = 0;
function schedule() {
  frame ||= requestAnimationFrame(() => {
    frame = 0;
    draw();
  });
}

export function renderOverview(o, accounts) {
  base = { o, accounts, t: ms(o.now) };
  pending = pending.filter(p => p.at > base.t);
  for (const [id, at] of firstEnd) if (at < base.t - 60 * MINUTE) firstEnd.delete(id);
  const colors = draw();
  drawClock($("#clock"), { quarters: o.quarters, colors, accounts: accounts.filter(a => a.kind !== "static") });
  fill($("#o-accounts"), accountsTable(accounts));
}

const providers = new Providers($("#o-models"), $("#o-models-filter"));

export function renderSide(models, keys) {
  providers.render(models);
  fill($("#o-keys"), keyUsageTable(keys, k => { location.hash = `#usage?since=today&by=model&key=${encodeURIComponent(k.name)}`; }));
}
