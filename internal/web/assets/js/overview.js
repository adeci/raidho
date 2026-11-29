import { $, h, fill, element } from "./dom.js";
import { int, tok, money, pct, hm, now, tzAbbr } from "./fmt.js";
import { accountsTable, prompt, elOf } from "./tables.js";
import { palette, drawActivity, legend } from "./chart.js";
import { drawClock, setPoolLive } from "./clock.js";
import { Providers } from "./providers.js";
import { UsagePanel } from "./usage-panel.js";
import { morphNumber, morphReset } from "./morph.js";

const SPAN_KEY = "raidho-activity-span";
const SPANS = ["1h", "6h", "24h", "7d", "30d"];
const DEFAULT_SPAN = "6h";

const METRIC_KEY = "raidho-activity-metric";
const METRICS = ["req", "tok", "$"];
const DEFAULT_METRIC = "req";

const INFLIGHT_DEBOUNCE_MS = 80;
const INFLIGHT_MAX_WAIT_MS = 180;

const serverDay = iso => (/^\d{4}-\d\d-\d\d/.exec(String(iso || ""))?.[0] || "");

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
let lastAccounts = null;
let lastClock = null;
let lastActivitySpan = null;
let pendingSpanSwitch = false;
let apmMaxRefs = null;
const capRefs = {};

export const activitySpan = () => curSpan;

export function initActivitySpan(onPick) {
  const el = $("#act-span");
  fill(el, SPANS.map(v => h("button", {
    type: "button",
    "aria-pressed": String(v === curSpan),
    onclick: () => {
      if (curSpan === v) return;
      curSpan = v;
      pendingSpanSwitch = true;
      try { localStorage.setItem(SPAN_KEY, v); } catch {}
      for (const b of el.children) b.setAttribute("aria-pressed", String(b.textContent === v));
      onPick(v);
    },
  }, v)));
}

function redrawActivity({ metricSwitch = false, duration } = {}) {
  if (!lastActivity) return;
  const { activity, ups, colors } = lastActivity;
  const isSwitch = metricSwitch || pendingSpanSwitch || (lastActivitySpan != null && lastActivitySpan !== activity.span);
  if (!metricSwitch) pendingSpanSwitch = false;
  lastActivitySpan = activity.span;
  const dur = duration !== undefined ? duration : (isSwitch ? 360 : 280);
  const { peak, formattedPeak, unit } = drawActivity($("#apm"), $("#strip"), $("#apm-axis"), activity, colors, curMetric, { duration: dur });
  const maxEl = $("#apm-max");
  if (!apmMaxRefs || !apmMaxRefs.numEl.isConnected) {
    const numEl = h("b");
    const unitNode = document.createTextNode("");
    fill(maxEl, "max ", numEl, unitNode);
    apmMaxRefs = { numEl, unitNode };
  }
  morphNumber(apmMaxRefs.numEl, formattedPeak, peak, { duration: dur === 0 ? 0 : (isSwitch ? 320 : 280), ...(metricSwitch ? { dir: 1 } : null) });
  const uTxt = ` / ${unit}`;
  if (apmMaxRefs.unitNode.nodeValue !== uTxt) apmMaxRefs.unitNode.nodeValue = uTxt;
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
      redrawActivity({ metricSwitch: true });
    },
  }, v)));
}

let feedLive = false;
let lastPeak = null;
let lastActive = new Map();
let currentInFlight = null;
let lastOverviewInFlight = null;
let settledInFlight = null;
let pendingInFlight = null;
let inflightTimer = 0;
let inflightSince = 0;
let lastTotalsSeq = 0;
let lastTotalsDay = "";

function ensureInFlightCaption() {
  const el = $("#c-inflight");
  if (!el) return null;
  if (capRefs.inflight && capRefs.inflight.el === el && capRefs.inflight.b.isConnected) return capRefs.inflight;
  el.closest(".fig")?.classList.add("fig-live");
  const b = h("b");
  const atNode = document.createTextNode("");
  fill(el,
    h("span.fig-lbl", "in flight", h("i.live-dot", { "aria-hidden": "true" })),
    h("span.sub", "peak ", b, atNode));
  return (capRefs.inflight = { el, b, atNode });
}

function patchInFlightCaption(peakInfo) {
  const ref = ensureInFlightCaption();
  if (!ref) return;
  const peak = peakInfo?.peak || 0;
  morphNumber(ref.b, int(peak), peak);
  const abbr = peakInfo?.at ? tzAbbr(peakInfo.at) : "";
  const atTxt = peakInfo?.at ? ` at ${hm(peakInfo.at)}${abbr ? " " + abbr : ""}` : "";
  if (ref.atNode.nodeValue !== atTxt) ref.atNode.nodeValue = atTxt;
}

function patchRequestsCaption(t, monthScrubbed) {
  const el = $("#c-requests");
  if (!el) return;
  let ref = capRefs.requests;
  if (!ref || ref.el !== el || !ref.b.isConnected) {
    const b = h("b");
    const scrubNum = h("span");
    const scrubEl = h("span.ok", { hidden: true }, " · ", scrubNum, " scrubbed");
    fill(el, "requests today", h("span.sub", b, " attempts", scrubEl));
    ref = capRefs.requests = { el, b, scrubEl, scrubNum };
  }
  morphNumber(ref.b, int(t.attempts), t.attempts);
  const n = t.scrubbed_requests || 0;
  ref.scrubEl.hidden = !(n > 0);
  if (n > 0) {
    morphNumber(ref.scrubNum, int(n), n);
    const tip = monthScrubbed > 0 ? `${int(monthScrubbed)} scrubbed this month` : "";
    if (ref.scrubEl.title !== tip) ref.scrubEl.title = tip;
  } else {
    morphReset(ref.scrubNum);
  }
}

function patchTokensCaption(t) {
  const el = $("#c-tokens");
  if (!el) return;
  let ref = capRefs.tokens;
  if (!ref || ref.el !== el || !ref.b.isConnected) {
    const b = h("b");
    fill(el, "tokens today", h("span.sub", b, " cached"));
    ref = capRefs.tokens = { el, b };
  }
  const p = prompt(t);
  const ratio = p ? t.cache_read / p : 0;
  morphNumber(ref.b, pct(ratio), Math.round(ratio * 100));
}

function patchCostCaption(o) {
  const el = $("#c-cost");
  if (!el) return;
  let ref = capRefs.cost;
  if (!ref || ref.el !== el || !ref.b.isConnected) {
    const b = h("b");
    const unpNum = h("span");
    const unpEl = h("span.warn", { hidden: true }, ", ", unpNum, " unpriced");
    fill(el, "API-equivalent today", h("span.sub", b, " this month", unpEl));
    ref = capRefs.cost = { el, b, unpEl, unpNum };
  }
  morphNumber(ref.b, money(o.month.cost_micros, o.month.unpriced), o.month.cost_micros);
  const u = o.today.unpriced || 0;
  ref.unpEl.hidden = !(u > 0);
  if (u > 0) morphNumber(ref.unpNum, int(u), u);
  else morphReset(ref.unpNum);
}

function applyInFlight(n) {
  inflightTimer = 0;
  inflightSince = 0;
  pendingInFlight = null;
  settledInFlight = n;
  const el = $("#f-inflight");
  morphNumber(el, int(n), n, { duration: 320 });
  const fig = el?.closest(".fig");
  if (fig) {
    fig.classList.add("fig-live");
    fig.classList.toggle("is-active", n > 0);
  }
  if (lastPeak && n > lastPeak.peak) {
    lastPeak = { day: lastPeak.day, peak: n, at: now() };
    patchInFlightCaption(lastPeak);
  }
}

export function setFeedLive(live) {
  const next = !!live;
  if (feedLive === next) return;
  feedLive = next;
  if (!feedLive) {
    currentInFlight = null;
    if (lastOverviewInFlight !== null) {
      clearTimeout(inflightTimer);
      applyInFlight(lastOverviewInFlight);
    }
  }
}

export function setInFlight(n, active) {
  if (active instanceof Map) {
    lastActive = active;
    setPoolLive($("#clock"), lastActive);
  }
  if (n == null) return;
  currentInFlight = n;
  if (settledInFlight === null) {
    clearTimeout(inflightTimer);
    applyInFlight(n);
    return;
  }
  pendingInFlight = n;
  const t = performance.now();
  if (!inflightSince) inflightSince = t;
  const wait = Math.max(0, Math.min(INFLIGHT_DEBOUNCE_MS, INFLIGHT_MAX_WAIT_MS - (t - inflightSince)));
  clearTimeout(inflightTimer);
  if (wait === 0) {
    applyInFlight(n);
    return;
  }
  inflightTimer = setTimeout(() => {
    applyInFlight(pendingInFlight);
  }, wait);
}

function upstreams(accounts, o, buckets) {
  const seen = new Map();
  for (const a of accounts) if (!seen.has(a.upstream)) seen.set(a.upstream, element(a.kind, a.auth));
  const extra = new Set();
  for (const b of [...buckets, ...(o.quarters || [])]) {
    for (const map of [b.attempts, b.tokens_by_upstream, b.cost_by_upstream]) {
      for (const name of Object.keys(map || {})) if (!seen.has(name)) extra.add(name);
    }
  }
  for (const name of [...extra].sort()) seen.set(name, elOf(name));
  return [...seen].map(([name, el]) => ({ name, el }));
}

function applyTotals(msg, isSnapshot = false) {
  if (!msg?.today || !msg?.month) return;
  const seq = Number(msg.totals_seq) || 0;
  const day = serverDay(msg.now);
  if (!isSnapshot) {
    if (day && lastTotalsDay && day < lastTotalsDay) return;
    if (seq > 0 && lastTotalsSeq > 0 && seq < lastTotalsSeq && (!day || !lastTotalsDay || day === lastTotalsDay)) return;
  }
  if (isSnapshot || seq > lastTotalsSeq || (day && lastTotalsDay && day > lastTotalsDay)) {
    lastTotalsSeq = seq;
  }
  if (day) lastTotalsDay = day;
  const t = msg.today;
  morphNumber($("#f-requests"), int(t.requests), t.requests, { duration: 320 });
  patchRequestsCaption(t, msg.month.scrubbed_requests);
  const totalTok = prompt(t) + t.output;
  morphNumber($("#f-tokens"), tok(totalTok), totalTok, { duration: 320 });
  patchTokensCaption(t);
  morphNumber($("#f-cost"), money(t.cost_micros, t.unpriced), t.cost_micros, { duration: 320 });
  patchCostCaption(msg);
}

export function setLiveTotals(msg, isSnapshot = false) {
  applyTotals(msg, isSnapshot);
}

function headline(o) {
  lastOverviewInFlight = o.in_flight || 0;
  if (!feedLive) {
    clearTimeout(inflightTimer);
    applyInFlight(lastOverviewInFlight);
  }
  patchInFlightCaption(lastPeak);
  applyTotals(o, false);
}

export function renderOverview(o, accounts) {
  const oDay = serverDay(o.now);
  const oPeak = o.peak_in_flight || 0;
  const curLive = currentInFlight ?? (o.in_flight || 0);
  if (!lastPeak || (oDay && lastPeak.day && oDay !== lastPeak.day)) {
    lastPeak = {
      day: oDay,
      peak: Math.max(oPeak, curLive),
      at: oPeak >= curLive ? o.peak_at : now(),
    };
  } else {
    if (!lastPeak.day && oDay) lastPeak.day = oDay;
    const best = Math.max(lastPeak.peak, oPeak, curLive);
    if (best > lastPeak.peak) {
      lastPeak.peak = best;
      lastPeak.at = oPeak >= best && o.peak_at ? o.peak_at : now();
    } else if (oPeak === lastPeak.peak && o.peak_at && !lastPeak.at) {
      lastPeak.at = o.peak_at;
    }
  }
  headline(o);
  const activity = o.activity || { span: curSpan, bucket_ms: 180e3, buckets: [] };
  const ups = upstreams(accounts, o, activity.buckets);
  const colors = palette(ups);
  lastAccounts = accounts;
  lastActivity = { activity, ups, colors };
  lastClock = {
    quarters: o.quarters || [],
    colors,
    accounts: accounts.filter(a => a.kind !== "static"),
  };
  redrawActivity();
  drawClock($("#clock"), { ...lastClock, active: lastActive });
  fill($("#o-accounts"), accountsTable(accounts));
}

export function redrawOverviewTimes() {
  if (lastPeak) patchInFlightCaption(lastPeak);
  if (lastActivity) redrawActivity({ duration: 0 });
  if (lastClock) drawClock($("#clock"), { ...lastClock, active: lastActive });
  if (lastAccounts) fill($("#o-accounts"), accountsTable(lastAccounts));
  if (usagePanel?.data) usagePanel.redraw(0);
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
