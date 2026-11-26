import { $, h, fill, element } from "./dom.js";
import { int, tok, money, pct, hm, now } from "./fmt.js";
import { accountsTable, prompt, elOf } from "./tables.js";
import { palette, drawActivity, legend } from "./chart.js";
import { drawClock, setPoolLive } from "./clock.js";
import { Providers } from "./providers.js";
import { UsagePanel } from "./usage-panel.js";

const SPAN_KEY = "raidho-activity-span";
const SPANS = ["1h", "6h", "24h", "7d", "30d"];
const DEFAULT_SPAN = "6h";

const METRIC_KEY = "raidho-activity-metric";
const METRICS = ["req", "tok", "$"];
const DEFAULT_METRIC = "req";

function loadChoice(key, valid, fallback) {
  try {
    const v = localStorage.getItem(key);
    if (valid.includes(v)) return v;
  } catch {}
  return fallback;
}

let curSpan = loadChoice(SPAN_KEY, SPANS, DEFAULT_SPAN);
let curMetric = loadChoice(METRIC_KEY, METRICS, DEFAULT_METRIC);
let lastActivity = null;

export const activitySpan = () => curSpan;

export function initActivitySpan(onPick) {
  const el = $("#act-span");
  fill(el, SPANS.map(v => h("button", {
    type: "button",
    "aria-pressed": String(v === curSpan),
    onclick: () => {
      if (curSpan === v) return;
      curSpan = v;
      try { localStorage.setItem(SPAN_KEY, v); } catch {}
      for (const b of el.children) b.setAttribute("aria-pressed", String(b.textContent === v));
      onPick(v);
    },
  }, v)));
}

function redrawActivity() {
  if (!lastActivity) return;
  const { activity, ups, colors } = lastActivity;
  const { formattedPeak, unit } = drawActivity($("#apm"), $("#strip"), $("#apm-axis"), activity, colors, curMetric);
  fill($("#apm-max"), "max ", h("b", formattedPeak), ` / ${unit}`);
  legend($("#apm-legend"), ups, activity.buckets, curMetric);
}

export function initActivityMetric() {
  const el = $("#act-metric");
  fill(el, METRICS.map(v => h("button", {
    type: "button",
    "aria-pressed": String(v === curMetric),
    onclick: () => {
      if (curMetric === v) return;
      curMetric = v;
      try { localStorage.setItem(METRIC_KEY, v); } catch {}
      for (const b of el.children) b.setAttribute("aria-pressed", String(b.textContent === v));
      redrawActivity();
    },
  }, v)));
}

const unpriced = n => (n ? h("span.warn", `, ${int(n)} unpriced`) : null);
const scrubbed = (n, month) => (n > 0 ? h("span.ok", { title: month > 0 ? `${int(month)} scrubbed this month` : null }, ` · ${int(n)} scrubbed`) : null);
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
let lastActive = new Map();

export function setInFlight(n, active) {
  fill($("#f-inflight"), int(n));
  if (lastPeak && n > lastPeak.peak) {
    lastPeak = { peak: n, at: now() };
    fill($("#c-inflight"), "in flight", sub("peak ", h("b", int(lastPeak.peak)), ` at ${hm(lastPeak.at)}`));
  }
  if (active instanceof Map) {
    lastActive = active;
    setPoolLive($("#clock"), lastActive);
  }
}

function upstreams(accounts, o, buckets) {
  const seen = new Map();
  for (const a of accounts) if (!seen.has(a.upstream)) seen.set(a.upstream, element(a.kind, a.auth));
  for (const b of [...buckets, ...(o.quarters || [])]) {
    for (const map of [b.attempts, b.tokens_by_upstream, b.cost_by_upstream]) {
      for (const name of Object.keys(map || {})) if (!seen.has(name)) seen.set(name, elOf(name));
    }
  }
  return [...seen].map(([name, el]) => ({ name, el }));
}

function headline(o) {
  const t = o.today;
  fill($("#f-inflight"), int(o.in_flight));
  fill($("#c-inflight"), "in flight", sub("peak ", h("b", int(o.peak_in_flight)), o.peak_at ? ` at ${hm(o.peak_at)}` : ""));
  ease($("#f-requests"), t.requests, int);
  fill($("#c-requests"), "requests today", sub(h("b", int(t.attempts)), " attempts", scrubbed(t.scrubbed_requests, o.month?.scrubbed_requests)));
  ease($("#f-tokens"), prompt(t) + t.output, tok);
  fill($("#c-tokens"), "tokens today", sub(h("b", pct(prompt(t) ? t.cache_read / prompt(t) : 0)), " cached"));
  ease($("#f-cost"), t.cost_micros, v => money(v, t.unpriced));
  fill($("#c-cost"), "API-equivalent today", sub(h("b", money(o.month.cost_micros, o.month.unpriced)), " this month", unpriced(t.unpriced)));
}

export function renderOverview(o, accounts) {
  lastPeak = { peak: o.peak_in_flight, at: o.peak_at };
  headline(o);
  const activity = o.activity || { span: curSpan, bucket_ms: 180e3, buckets: [] };
  const ups = upstreams(accounts, o, activity.buckets);
  const colors = palette(ups);
  lastActivity = { activity, ups, colors };
  redrawActivity();
  drawClock($("#clock"), {
    quarters: o.quarters || [],
    colors,
    accounts: accounts.filter(a => a.kind !== "static"),
    active: lastActive,
  });
  fill($("#o-accounts"), accountsTable(accounts));
}

const providers = new Providers($("#o-models"), $("#o-models-filter"), $("#o-models-meta"));

export function renderSide(models) {
  providers.render(models);
}

let usagePanel = null;

export function initUsagePanel(onFetch) {
  usagePanel = new UsagePanel(onFetch);
}

export const usageSeriesParams = () => (usagePanel ? usagePanel.params() : { span: "7d", by: "key" });

export function renderUsageSeries(data) {
  usagePanel?.render(data);
}
