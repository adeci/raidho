import { $, h, fill, element } from "./dom.js";
import { int, tok, money, pct, hm, now } from "./fmt.js";
import { accountsTable, keyUsageTable, prompt, elOf } from "./tables.js";
import { palette, drawMinutes, legend } from "./chart.js";
import { drawClock } from "./clock.js";
import { Providers } from "./providers.js";

const unpriced = n => (n ? h("span.warn", `, ${int(n)} unpriced`) : null);
const sub = (...kids) => h("span.sub", ...kids);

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

let lastPeak = null;

export function setInFlight(n) {
  fill($("#f-inflight"), int(n));
  if (lastPeak && n > lastPeak.peak) {
    lastPeak = { peak: n, at: now() };
    fill($("#c-inflight"), "in flight", sub("peak ", h("b", int(lastPeak.peak)), ` at ${hm(lastPeak.at)}`));
  }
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

export function renderOverview(o, accounts) {
  lastPeak = { peak: o.peak_in_flight, at: o.peak_at };
  headline(o);
  const ups = upstreams(accounts, o);
  const colors = palette(ups);
  const max = drawMinutes($("#apm"), $("#strip"), o.minutes, colors);
  fill($("#apm-max"), "max ", h("b", int(max)), " / min");
  legend($("#apm-legend"), ups, o.minutes);
  drawClock($("#clock"), { quarters: o.quarters, colors, accounts: accounts.filter(a => a.kind !== "static") });
  fill($("#o-accounts"), accountsTable(accounts));
}

const providers = new Providers($("#o-models"), $("#o-models-filter"));

export function renderSide(models, keys) {
  providers.render(models);
  fill($("#o-keys"), keyUsageTable(keys, k => { location.hash = `#usage?since=today&by=model&key=${encodeURIComponent(k.name)}`; }));
}
