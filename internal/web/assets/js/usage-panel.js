import { $, h, s, fill, glyph } from "./dom.js";
import { int, tok, money, pct, stamp, ago } from "./fmt.js";
import { elOf } from "./tables.js";
import { palette, elementShade, bucketLabel, axisTicks, renderAxisTicks, spanDir, formatMetric } from "./chart.js";
import { renderSplineChart, showTooltip, hideTooltip } from "./spline.js";
import { morphNumber } from "./morph.js";

const BY_KEY = "raidho-usage-by";
const METRIC_KEY = "raidho-usage-metric";
const SPAN_KEY = "raidho-usage-span";
const CUM_KEY = "raidho-usage-cum";
const LOG_KEY = "raidho-usage-log";
const COLORS_KEY = "raidho-usage-colors";
const COLOR_LRU_CAP = 64;

const BY_OPTS = [["key", "by key"], ["model", "by model"]];
const METRIC_OPTS = [["$", "$"], ["tok", "tok"], ["req", "req"]];
const SPAN_OPTS = [["24h", "24h"], ["7d", "7d"], ["30d", "30d"]];

const SERIES_PALETTE = [
  "var(--s1)",
  "var(--s2)",
  "var(--s3)",
  "var(--s4)",
  "var(--s5)",
  "var(--s6)",
  "var(--s7)",
  "var(--s8)",
];
const SWATCH_SLOT = new Map([
  ["#c9a25e", 0], ["#55a394", 1], ["#9384d6", 2], ["#d8734f", 3],
  ["#84a973", 4], ["#6aa6d6", 5], ["#d47490", 6], ["#b57fb0", 7],
]);
const OTHER_COLOR = "var(--s-other)";
const TOP_N = 6;

const reducedMotion = () => typeof matchMedia === "function" && matchMedia("(prefers-reduced-motion: reduce)").matches;
const cmpStr = (a, b) => (a < b ? -1 : a > b ? 1 : 0);

function fnv1a(str) {
  let hash = 0x811c9dc5;
  for (let i = 0; i < str.length; i++) {
    hash ^= str.charCodeAt(i);
    hash = Math.imul(hash, 0x01000193);
  }
  return hash >>> 0;
}

function loadChoice(key, valid, fallback) {
  try {
    const v = localStorage.getItem(key);
    if (valid.includes(v)) return v;
  } catch {}
  return fallback;
}

function saveChoice(key, value) {
  try { localStorage.setItem(key, value); } catch {}
}

function makeColorBucket() {
  return { slots: new Map(), map: new Map(), counts: new Array(SERIES_PALETTE.length).fill(0) };
}

function loadColorRegistry() {
  const out = { key: makeColorBucket(), model: makeColorBucket() };
  try {
    const raw = localStorage.getItem(COLORS_KEY);
    if (!raw) return out;
    const parsed = JSON.parse(raw);
    if (!parsed || typeof parsed !== "object") return out;
    for (const mode of ["key", "model"]) {
      const entries = parsed[mode];
      if (!Array.isArray(entries)) continue;
      const bucket = out[mode];
      for (const pair of entries.slice(-COLOR_LRU_CAP)) {
        if (!Array.isArray(pair) || pair.length !== 2) continue;
        const [name, slot] = pair;
        if (typeof name !== "string" || !name) continue;
        if (!Number.isInteger(slot) || slot < 0 || slot >= SERIES_PALETTE.length) continue;
        if (bucket.slots.has(name)) {
          bucket.counts[bucket.slots.get(name)]--;
          bucket.slots.delete(name);
        }
        bucket.slots.set(name, slot);
        bucket.map.set(name, SERIES_PALETTE[slot]);
        bucket.counts[slot]++;
      }
    }
  } catch {}
  return out;
}

function saveColorRegistry(reg) {
  try {
    localStorage.setItem(COLORS_KEY, JSON.stringify({
      key: [...reg.key.slots.entries()].slice(-COLOR_LRU_CAP),
      model: [...reg.model.slots.entries()].slice(-COLOR_LRU_CAP),
    }));
  } catch {}
}

function attachSwapEnd(el) {
  el.addEventListener("animationend", e => {
    if (e.target === el) el.classList.remove("flame-swap");
  }, { once: true });
}

function metricVal(row, metric) {
  if (!row) return 0;
  if (metric === "tok") return row.tokens || 0;
  if (metric === "req") return row.requests || 0;
  return row.cost_micros || 0;
}

function seriesOf(item, metric) {
  if (metric === "tok") return item.series_tok || [];
  if (metric === "req") return item.series_req || [];
  return item.series_cost || [];
}

function cmpMetric(a, b, metric, nameKey) {
  if (metric === "tok") {
    return (b.tokens - a.tokens) || (b.cost_micros - a.cost_micros) || (b.requests - a.requests) || a[nameKey].localeCompare(b[nameKey]);
  }
  if (metric === "req") {
    return (b.requests - a.requests) || (b.tokens - a.tokens) || (b.cost_micros - a.cost_micros) || a[nameKey].localeCompare(b[nameKey]);
  }
  return (b.cost_micros - a.cost_micros) || (b.tokens - a.tokens) || (b.requests - a.requests) || a[nameKey].localeCompare(b[nameKey]);
}

function pct1(f) {
  if (!Number.isFinite(f) || f <= 0) return "0%";
  const p = f * 100;
  if (p < 0.1) return "<0.1%";
  if (p >= 99.95) return "100%";
  return `${p.toFixed(1)}%`;
}

function pctCell(f) {
  return f > 0 && f < 0.01 ? pct1(f) : pct(f);
}

function cacheRate(item) {
  const prompt = (item.input || 0) + (item.cache_read || 0) + (item.cache_write || 0);
  return prompt > 0 ? pct((item.cache_read || 0) / prompt) : "—";
}

function cacheNum(item) {
  const prompt = (item.input || 0) + (item.cache_read || 0) + (item.cache_write || 0);
  return prompt > 0 ? Math.round(((item.cache_read || 0) / prompt) * 100) : NaN;
}

function applyBar(td, val, maxVal, color, active) {
  td.style.setProperty("--bar-c", color);
  const w = active && maxVal > 0 && val > 0 ? Math.min(100, (val / maxVal) * 100) : 0;
  td.style.setProperty("--bar-w", `${w.toFixed(1)}%`);
}

function shortModelName(label, upstream) {
  if (upstream && label.startsWith(upstream + "/")) {
    return label.slice(upstream.length + 1);
  }
  return label;
}

const shortLeafLabel = leaf => shortModelName(leaf.label, leaf.upstream);
const modelShade = (leaf, fallbackUpstream) => elementShade(elOf(leaf.upstream || fallbackUpstream), fnv1a(leaf.label) % 3);
const modelTint = label => `tint-${(fnv1a(label) >>> 8) % 3}`;

function sameFocus(a, b) {
  if (!a || !b || a.kind !== b.kind) return false;
  if (a.kind === "item") return a.key === b.key;
  if (a.kind === "provider") return a.provider === b.provider;
  if (a.kind === "leaf") return a.parent === b.parent && a.model === b.model;
  if (a.kind === "other") return true;
  if (a.kind === "childOther") return a.parent === b.parent;
  return false;
}

function focusLabel(f) {
  if (!f) return "";
  if (f.kind === "item") return f.key;
  if (f.kind === "provider") return f.provider;
  if (f.kind === "leaf") return `${f.parent} › ${f.model}`;
  if (f.kind === "other") return "other";
  if (f.kind === "childOther") return `${f.parent} › other models`;
  return "";
}

function normalizeVisualWeights(rawShares, floors) {
  const n = rawShares.length;
  if (n === 0) return [];
  if (n === 1) return [1];
  const floorSum = floors.reduce((a, b) => a + b, 0);
  if (floorSum >= 1) {
    const shareSum = rawShares.reduce((a, b) => a + b, 0);
    if (shareSum > 0) {
      return floors.map((f, i) => 0.5 * (f / floorSum) + 0.5 * (rawShares[i] / shareSum));
    }
    return floors.map(f => f / floorSum);
  }
  const locked = new Array(n).fill(false);
  const out = rawShares.slice();
  for (let iter = 0; iter < n; iter++) {
    let lockedFloor = 0;
    let freeRaw = 0;
    let freeCount = 0;
    for (let i = 0; i < n; i++) {
      if (locked[i]) lockedFloor += floors[i];
      else {
        freeRaw += rawShares[i];
        freeCount++;
      }
    }
    const rem = Math.max(0, 1 - lockedFloor);
    let changed = false;
    for (let i = 0; i < n; i++) {
      if (locked[i]) {
        out[i] = floors[i];
      } else {
        const v = freeRaw > 0 ? (rawShares[i] / freeRaw) * rem : (freeCount > 0 ? rem / freeCount : 0);
        if (v < floors[i]) {
          locked[i] = true;
          out[i] = floors[i];
          changed = true;
        } else {
          out[i] = v;
        }
      }
    }
    if (!changed) break;
  }
  const sum = out.reduce((a, b) => a + b, 0);
  return sum > 0 ? out.map(v => v / sum) : rawShares;
}

function isTinyHyst(sh, px, baseShare, basePx, label, prev) {
  let shT = baseShare;
  let pxT = basePx;
  if (prev?.tail.has(label)) {
    shT = baseShare * 1.2;
    pxT = Math.ceil(basePx * 1.2);
  } else if (prev?.head.has(label)) {
    shT = baseShare * 0.8;
    pxT = Math.floor(basePx * 0.8);
  }
  return sh < shT || px < pxT;
}

function foldTier1(groups, total, metric, trackW, prev = null) {
  if (groups.length < 3 || !total) return { head: groups, tail: [] };
  const isTiny = g => {
    const sh = metricVal(g, metric) / total;
    return isTinyHyst(sh, sh * trackW, 0.03, 28, g.label, prev);
  };
  let split = groups.length;
  while (split > 0 && isTiny(groups[split - 1])) split--;
  if (split === 0) split = Math.max(1, Math.min(4, groups.length - 2));
  if (groups.length - split < 2) return { head: groups, tail: [] };
  return { head: groups.slice(0, split), tail: groups.slice(split) };
}

function foldOtherResidual(members, otherTotal, metric, trackW, pinLabel = null, prev = null) {
  if (members.length < 3 || !otherTotal) return { head: members, more: [] };
  const maxHead = Math.max(2, Math.floor(trackW / 28));
  const isTiny = g => {
    const sh = metricVal(g, metric) / otherTotal;
    return isTinyHyst(sh, sh * trackW, 0.02, 28, g.label, prev);
  };
  let split = members.length;
  while (split > 0 && isTiny(members[split - 1])) split--;
  if (split === 0) split = Math.max(1, Math.min(maxHead, 8, members.length - 2));
  if (split > maxHead && members.length - maxHead >= 2) split = maxHead;
  if (members.length - split < 2) return { head: members, more: [] };
  let head = members.slice(0, split);
  let more = members.slice(split);
  if (pinLabel && !head.some(g => g.label === pinLabel)) {
    const idx = more.findIndex(g => g.label === pinLabel);
    if (idx >= 0) {
      head = [...head, more[idx]];
      more = more.filter((_, i) => i !== idx);
      if (more.length === 1) {
        head = [...head, more[0]];
        more = [];
      }
    }
  }
  return { head, more };
}

function foldTier2Unzoomed(children, childSum, metric, parentPx, prev = null) {
  if (children.length < 2 || !childSum) return { mode: "items", head: children, tail: [] };
  if (parentPx < 100 || children.every(c => (metricVal(c, metric) / childSum) * parentPx < 22)) {
    return { mode: "summary", head: [], tail: children };
  }
  const isTiny = c => {
    const sp = metricVal(c, metric) / childSum;
    return isTinyHyst(sp, sp * parentPx, 0.04, 22, c.label, prev);
  };
  let split = children.length;
  while (split > 0 && isTiny(children[split - 1])) split--;
  if (split === 0) split = Math.max(1, Math.min(4, children.length - 2));
  if (children.length - split < 2) return { mode: "items", head: children, tail: [] };
  return { mode: "items", head: children.slice(0, split), tail: children.slice(split) };
}

function foldTier2Zoomed(children, childSum, metric, trackW, prev = null) {
  if (children.length < 2 || !childSum) return { head: children, tail: [] };
  const isTiny = c => {
    const sp = metricVal(c, metric) / childSum;
    return isTinyHyst(sp, sp * trackW, 0.025, 24, c.label, prev);
  };
  let split = children.length;
  while (split > 0 && isTiny(children[split - 1])) split--;
  if (split === 0) split = Math.max(1, Math.min(4, children.length - 2));
  if (children.length - split < 2) return { head: children, tail: [] };
  return { head: children.slice(0, split), tail: children.slice(split) };
}

function aggregateGroups(members, label, metric) {
  let requests = 0;
  let tokens = 0;
  let cost_micros = 0;
  let unpriced = 0;
  const childMap = new Map();
  for (const g of members) {
    requests += g.requests || 0;
    tokens += g.tokens || 0;
    cost_micros += g.cost_micros || 0;
    unpriced += g.unpriced || 0;
    for (const c of (g.children || [])) {
      if (metricVal(c, metric) <= 0) continue;
      let acc = childMap.get(c.label);
      if (!acc) {
        acc = { label: c.label, upstream: c.upstream || g.upstream || "", requests: 0, tokens: 0, cost_micros: 0, unpriced: 0 };
        childMap.set(c.label, acc);
      }
      acc.requests += c.requests || 0;
      acc.tokens += c.tokens || 0;
      acc.cost_micros += c.cost_micros || 0;
      acc.unpriced += c.unpriced || 0;
    }
  }
  const children = [...childMap.values()].sort((a, b) => cmpMetric(a, b, metric, "label"));
  return { label, requests, tokens, cost_micros, unpriced, children, members };
}

function aggregateChildren(members, label) {
  let requests = 0;
  let tokens = 0;
  let cost_micros = 0;
  let unpriced = 0;
  for (const c of members) {
    requests += c.requests || 0;
    tokens += c.tokens || 0;
    cost_micros += c.cost_micros || 0;
    unpriced += c.unpriced || 0;
  }
  return { label, requests, tokens, cost_micros, unpriced, members };
}

function makeFlameCell(isTier1, attrs, hasDot = isTier1) {
  const backEl = isTier1 ? h("span.fl-back", { "aria-hidden": "true" }, "←") : null;
  const dotEl = hasDot ? h("i.fl-dot") : null;
  const nameEl = h("span.fl-name");
  const pctEl = h("span.fl-pct");
  const inner = h("span.fl-in",
    backEl,
    dotEl,
    nameEl,
    h("span.fl-meta", h("span.fl-sep", "·"), pctEl));
  const btn = h(isTier1 ? "button.flame-cell.tier1" : "button.flame-cell.tier2", attrs, inner);
  return { btn, dotEl, nameEl, pctEl, dotColor: "" };
}

function patchFlameCell(cell, name, pctText, fit, dotColor = null) {
  if (cell.nameEl.textContent !== name) cell.nameEl.textContent = name;
  if (cell.pctEl.textContent !== pctText) cell.pctEl.textContent = pctText;
  if (cell.btn.dataset.fit !== fit) cell.btn.dataset.fit = fit;
  if (cell.dotEl && dotColor != null && cell.dotColor !== dotColor) {
    cell.dotEl.style.background = dotColor;
    cell.dotColor = dotColor;
  }
}

function initSeg(el, opts, current, onPick) {
  fill(el, opts.map(([value, text]) => h("button", {
    type: "button",
    "data-val": value,
    "aria-pressed": String(value === current),
    onclick: () => onPick(value),
  }, text)));
}

function syncSeg(el, current) {
  for (const b of el.children) {
    b.setAttribute("aria-pressed", String(b.dataset.val === current));
  }
}

export class UsagePanel {
  constructor(onFetch) {
    this.onFetch = onFetch;
    this.byEl = $("#u-by");
    this.metricEl = $("#u-metric");
    this.spanEl = $("#u-span");
    this.focusEl = $("#u-focus");
    this.moreEl = $("#u-more");
    this.flameEl = $("#u-flame");
    this.tableEl = $("#u-table");
    this.chartEl = $("#u-chart");

    this.by = loadChoice(BY_KEY, ["key", "model"], "key");
    this.metric = loadChoice(METRIC_KEY, ["$", "tok", "req"], "$");
    this.span = loadChoice(SPAN_KEY, ["24h", "7d", "30d"], "7d");
    this.cumulative = loadChoice(CUM_KEY, ["0", "1"], "0") === "1";
    this.logScale = loadChoice(LOG_KEY, ["0", "1"], "0") === "1";
    this.focus = null;
    this.zoom = null;
    this.data = null;

    this.colorRegistry = loadColorRegistry();
    this.foldMemory = new Map();

    this.flameCache = null;
    this.hasRenderedFlame = false;
    this.pendingFlameSwap = false;
    this.pendingChildOtherSwap = false;
    this.scrollTableToFocus = false;
    this.flameW = Math.round(this.flameEl.clientWidth || 0);
    this.flameResizeRaf = 0;
    this.flameAnimRestoreRaf = 0;
    this.lastPlan = null;

    this.tableCache = null;
    this.legendCache = null;
    this.pendingSwitch = false;
    this.lastChartSpan = null;
    this.lastChartBy = null;

    // Build stable chart scaffolding once so hover listeners persist across polls.
    this.legendEl = h("div.usage-legend", { "aria-label": "Plotted series" });
    this.logBtn = h("button.u-ctrl.u-log", {
      type: "button",
      "aria-pressed": String(this.logScale),
      onclick: () => this.toggleLogScale(),
    }, "log");
    this.cumBtn = h("button.u-ctrl.u-cum", {
      type: "button",
      "aria-pressed": String(this.cumulative),
      onclick: () => this.toggleCumulative(),
    }, "Σ");
    this.chartCtrlsEl = h("div.u-chart-ctrls", this.logBtn, this.cumBtn);
    this.syncLogBtn();
    this.syncCumBtn();
    this.svgEl = s("svg", { viewBox: "0 0 600 204", preserveAspectRatio: "none", role: "img", "aria-label": "Usage trend over time" });
    this.plotEl = h("div.usage-plot", this.svgEl);
    this.axisEl = h("div.axis.usage-axis", { "aria-hidden": "true" });
    fill(this.chartEl, this.legendEl, this.plotEl, this.axisEl);

    initSeg(this.byEl, BY_OPTS, this.by, v => {
      if (this.by === v) return;
      this.by = v;
      this.pendingSwitch = true;
      this.pendingFlameSwap = true;
      saveChoice(BY_KEY, v);
      syncSeg(this.byEl, v);
      this.focus = null;
      this.zoom = null;
      this.updateMoreLink();
      this.onFetch();
    });

    initSeg(this.metricEl, METRIC_OPTS, this.metric, v => {
      if (this.metric === v) return;
      this.metric = v;
      saveChoice(METRIC_KEY, v);
      syncSeg(this.metricEl, v);
      this.redraw(360);
    });

    initSeg(this.spanEl, SPAN_OPTS, this.span, v => {
      if (this.span === v) return;
      this.span = v;
      this.pendingSwitch = true;
      this.pendingFlameSwap = true;
      saveChoice(SPAN_KEY, v);
      syncSeg(this.spanEl, v);
      this.updateMoreLink();
      this.onFetch();
    });

    this.updateMoreLink();

    document.addEventListener("keydown", e => {
      if (e.defaultPrevented || e.isComposing) return;
      if (e.key !== "Escape" || (!this.focus && !this.zoom)) return;
      if ($('[data-view="overview"]')?.hidden) return;
      if (e.target?.closest?.("input, textarea, select, [contenteditable]")) return;
      this.stepBack();
    });

    this.flameRO = typeof ResizeObserver !== "undefined"
      ? new ResizeObserver(() => {
        const w = Math.round(this.flameEl.clientWidth || 0);
        if (!w || w === this.flameW) return;
        this.flameW = w;
        if (this.flameResizeRaf) return;
        this.flameResizeRaf = requestAnimationFrame(() => {
          this.flameResizeRaf = 0;
          if (!this.data) return;
          this.handleFlameResize();
        });
      })
      : null;
    this.flameRO?.observe(this.flameEl);

    this.redraw();
  }

  params() {
    return { span: this.span, by: this.by };
  }

  syncLogBtn() {
    if (!this.logBtn) return;
    const on = this.logScale;
    this.logBtn.setAttribute("aria-pressed", String(on));
    this.logBtn.classList.toggle("is-on", on);
    const title = on
      ? "Logarithmic Y scale — click for linear scale"
      : "Switch to logarithmic Y scale to reveal low-volume series";
    this.logBtn.title = title;
    this.logBtn.setAttribute("aria-label", title);
  }

  toggleLogScale() {
    this.logScale = !this.logScale;
    saveChoice(LOG_KEY, this.logScale ? "1" : "0");
    this.syncLogBtn();
    if (!this.data) return;
    const sorted = this.sortedItems();
    const colors = this.colorMap(sorted);
    const plan = this.lastPlan || this.computePlan();
    this.renderChart(sorted, colors, 360, plan);
  }

  syncCumBtn() {
    if (!this.cumBtn) return;
    const on = this.cumulative;
    this.cumBtn.setAttribute("aria-pressed", String(on));
    this.cumBtn.classList.toggle("is-on", on);
    const title = on
      ? "Showing cumulative totals — click for per-bucket rate"
      : "Show cumulative totals over span";
    this.cumBtn.title = title;
    this.cumBtn.setAttribute("aria-label", title);
  }

  toggleCumulative() {
    this.cumulative = !this.cumulative;
    saveChoice(CUM_KEY, this.cumulative ? "1" : "0");
    this.syncCumBtn();
    if (!this.data) return;
    const sorted = this.sortedItems();
    const colors = this.colorMap(sorted);
    const plan = this.lastPlan || this.computePlan();
    this.renderChart(sorted, colors, 360, plan);
  }

  updateMoreLink() {
    const href = `#usage?by=${this.by}&since=${this.span}`;
    fill(this.moreEl, h("a.more", { href }, "more"));
  }

  trackWidth() {
    const w = Math.round(this.flameEl.clientWidth || this.flameW || 0);
    if (w > 0) this.flameW = w;
    return Math.max(240, (w || 1000) - 2);
  }

  viewModeOf(z = this.zoom) {
    return z?.kind === "group" && z.fromOther ? `other-group:${z.label}` : "root";
  }

  parentFocus(label) {
    const by = this.data?.by || this.by;
    return by === "key" ? { kind: "item", key: label } : { kind: "provider", provider: label };
  }

  hasFlameGroup(label) {
    const flame = this.data?.flame || [];
    return flame.some(g => g.label === label && metricVal(g, this.metric) > 0);
  }

  setZoomAndFocus(nextZoom, nextFocus, { swapChildOther = false, scrollTable = false } = {}) {
    if (this.viewModeOf(this.zoom) !== this.viewModeOf(nextZoom)) {
      this.pendingFlameSwap = true;
    } else if ((this.zoom?.kind === "other") !== (nextZoom?.kind === "other")) {
      this.pendingChildOtherSwap = true;
    }
    if (swapChildOther) this.pendingChildOtherSwap = true;
    if (scrollTable) this.scrollTableToFocus = true;
    this.zoom = nextZoom;
    this.focus = nextFocus;
    this.redraw();
  }

  clearAll() {
    this.setZoomAndFocus(null, null);
  }

  zoomToOther() {
    this.setZoomAndFocus({ kind: "other" }, { kind: "other" }, { scrollTable: true });
  }

  toggleOther() {
    if (this.zoom?.kind === "other") return this.clearAll();
    this.zoomToOther();
  }

  zoomToChildOther(parent) {
    const by = this.data?.by || this.by;
    this.setZoomAndFocus(
      { kind: "group", label: parent, fromOther: !!this.zoom?.fromOther, childOther: true },
      { kind: "childOther", parent },
      { swapChildOther: true, scrollTable: by === "model" },
    );
  }

  exitChildOther() {
    if (this.zoom?.kind !== "group" || !this.zoom.childOther) return;
    this.setZoomAndFocus(
      { kind: "group", label: this.zoom.label, fromOther: !!this.zoom.fromOther },
      this.parentFocus(this.zoom.label),
      { swapChildOther: true },
    );
  }

  stepBack() {
    const z = this.zoom;
    const f = this.focus;
    const by = this.data?.by || this.by;
    if (z?.kind === "group") {
      if (z.childOther) {
        const isChildFocus = (by === "key" && f?.kind === "leaf") || (by === "model" && f?.kind === "item");
        if (isChildFocus) {
          this.setZoomAndFocus(z, { kind: "childOther", parent: z.label });
        } else {
          this.exitChildOther();
        }
        return;
      }
      const isChildFocus = (by === "key" && f?.kind === "leaf") || (by === "model" && f?.kind === "item");
      if (isChildFocus) {
        this.setZoomAndFocus(z, this.parentFocus(z.label));
      } else if (z.fromOther) {
        this.zoomToOther();
      } else {
        this.clearAll();
      }
      return;
    }
    if (z?.kind === "other") {
      this.clearAll();
      return;
    }
    if (f) this.clearAll();
  }

  toggleParent(label, fromOther = false) {
    if (this.zoom?.kind === "group" && this.zoom.label === label) {
      if (this.zoom.childOther) return this.exitChildOther();
      if (this.zoom.fromOther) return this.zoomToOther();
      return this.clearAll();
    }
    const nextZoom = this.hasFlameGroup(label) ? { kind: "group", label, fromOther } : null;
    this.setZoomAndFocus(nextZoom, this.parentFocus(label));
  }

  toggleItem(item) {
    const by = this.data?.by || this.by;
    const plan = this.lastPlan || this.computePlan();
    if (by === "key") {
      const exactKey = this.focus?.kind === "item" && this.focus.key === item.key;
      if (exactKey && (!this.zoom || (this.zoom.kind === "group" && this.zoom.label === item.key && !this.zoom.childOther))) {
        this.clearAll();
      } else {
        const hasG = this.hasFlameGroup(item.key);
        const inOther = hasG && plan.rootOtherLabels.has(item.key);
        this.setZoomAndFocus(
          hasG ? { kind: "group", label: item.key, fromOther: inOther } : null,
          { kind: "item", key: item.key },
        );
      }
    } else {
      const target = { kind: "item", key: item.key };
      if (sameFocus(this.focus, target)) {
        this.clearAll();
      } else {
        const up = item.upstream;
        const hasG = !!(up && this.hasFlameGroup(up));
        const inOther = hasG && plan.rootOtherLabels.has(up);
        const childOther = hasG && plan.zoomedChildOtherFor(up).labels.has(item.key);
        const swapChildOther = !!(hasG && this.zoom?.kind === "group" && this.zoom.label === up && !!this.zoom.childOther !== childOther);
        this.setZoomAndFocus(
          hasG ? { kind: "group", label: up, fromOther: inOther, childOther } : null,
          target,
          { swapChildOther },
        );
      }
    }
  }

  toggleLeaf(parent, model, fromOther = false) {
    const by = this.data?.by || this.by;
    const target = by === "key" ? { kind: "leaf", parent, model } : { kind: "item", key: model };
    const inChildOther = !!(this.zoom?.kind === "group" && this.zoom.label === parent && this.zoom.childOther);
    if (sameFocus(this.focus, target)) {
      if (inChildOther) {
        this.setZoomAndFocus(this.zoom, { kind: "childOther", parent });
      } else if (this.zoom?.kind === "group" && this.zoom.label === parent) {
        this.setZoomAndFocus(this.zoom, this.parentFocus(parent));
      } else {
        this.setZoomAndFocus(this.zoom, null);
      }
    } else {
      const nextZoom = this.hasFlameGroup(parent)
        ? { kind: "group", label: parent, fromOther, childOther: inChildOther }
        : this.zoom;
      this.setZoomAndFocus(nextZoom, target);
    }
  }

  render(data) {
    const userSwitch = this.pendingSwitch
      || (this.lastChartSpan != null && data?.span && data.span !== this.lastChartSpan)
      || (this.lastChartBy != null && data?.by && data.by !== this.lastChartBy);
    this.pendingSwitch = false;
    if (userSwitch) this.pendingFlameSwap = true;
    this.data = data;
    this.redraw(userSwitch ? 360 : 280, { fromPoll: !userSwitch });
  }

  handleFlameResize() {
    const prevPlan = this.lastPlan;
    const sorted = this.sortedItems();
    const colors = this.colorMap(sorted);
    const plan = this.computePlan();
    const prevZoom = this.zoom;
    const prevFocus = this.focus;
    this.pruneFocus(plan);
    this.finalizePlan(plan);
    this.lastPlan = plan;
    this.renderFlame(sorted, colors, plan, { fromResize: true });

    const otherAffected = this.focus?.kind === "other"
      || this.focus?.kind === "childOther"
      || this.zoom?.kind === "other"
      || this.zoom?.fromOther
      || this.zoom?.childOther
      || prevZoom !== this.zoom
      || prevFocus !== this.focus;
    if (otherAffected) {
      const sameSet = (a, b) => a && b && a.size === b.size && [...a].every(k => b.has(k));
      const changed = prevZoom !== this.zoom
        || prevFocus !== this.focus
        || !sameSet(prevPlan?.rootOtherLabels, plan.rootOtherLabels)
        || !sameSet(prevPlan?.zoomedChildOtherLabels, plan.zoomedChildOtherLabels);
      if (changed) {
        this.renderFocusPill(plan);
        this.renderTable(sorted, colors, plan);
        this.renderChart(sorted, colors, 0, plan);
      }
    }
  }

  sortedItems() {
    const raw = Array.isArray(this.data?.items) ? this.data.items : [];
    return [...raw].sort((a, b) => cmpMetric(a, b, this.metric, "key"));
  }

  colorMap(sorted) {
    const by = this.data?.by || this.by;
    const reg = this.colorRegistry[by] || this.colorRegistry.key;
    const custom = new Map();
    const activeOrder = [];
    const seenBatch = new Set();
    for (const it of sorted) {
      if (by === "key" && it.color) custom.set(it.key, it.color);
      if (!seenBatch.has(it.key)) {
        seenBatch.add(it.key);
        activeOrder.push(it.key);
      }
    }
    if (by === "key" && Array.isArray(this.data?.flame)) {
      for (const g of this.data.flame) {
        if (g.color && !custom.has(g.label)) custom.set(g.label, g.color);
        if (!seenBatch.has(g.label)) {
          seenBatch.add(g.label);
          activeOrder.push(g.label);
        }
      }
    }
    const activeCounts = new Array(SERIES_PALETTE.length).fill(0);
    for (const hex of custom.values()) {
      const slot = SWATCH_SLOT.get(hex.toLowerCase());
      if (slot !== undefined) activeCounts[slot]++;
    }
    const unseen = [];
    let dirty = false;
    for (const name of activeOrder) {
      if (custom.has(name)) continue;
      if (reg.slots.has(name)) {
        const slot = reg.slots.get(name);
        activeCounts[slot]++;
        reg.slots.delete(name);
        reg.slots.set(name, slot);
      } else {
        unseen.push(name);
      }
    }
    if (unseen.length) {
      dirty = true;
      for (const name of unseen) {
        const start = fnv1a(name) % SERIES_PALETTE.length;
        let bestSlot = start;
        let bestActive = activeCounts[start];
        let bestGlobal = reg.counts[start];
        for (let step = 1; step < SERIES_PALETTE.length; step++) {
          const slot = (start + step) % SERIES_PALETTE.length;
          const ac = activeCounts[slot];
          const gc = reg.counts[slot];
          if (ac < bestActive || (ac === bestActive && gc < bestGlobal)) {
            bestSlot = slot;
            bestActive = ac;
            bestGlobal = gc;
          }
        }
        activeCounts[bestSlot]++;
        reg.counts[bestSlot]++;
        reg.slots.set(name, bestSlot);
        reg.map.set(name, SERIES_PALETTE[bestSlot]);
      }
    }
    const memCap = Math.max(COLOR_LRU_CAP, seenBatch.size);
    while (reg.slots.size > memCap) {
      const oldest = reg.slots.keys().next().value;
      if (oldest === undefined) break;
      const oldSlot = reg.slots.get(oldest);
      reg.slots.delete(oldest);
      reg.map.delete(oldest);
      reg.counts[oldSlot]--;
      dirty = true;
    }
    if (dirty) saveColorRegistry(this.colorRegistry);
    if (!custom.size) return reg.map;
    const out = new Map(reg.map);
    for (const [name, hex] of custom) out.set(name, hex);
    return out;
  }

  foldKey(zoomKey) {
    const by = this.data?.by || this.by;
    const span = this.data?.span || this.span;
    return `${by}|${this.metric}|${span}|${zoomKey}`;
  }

  rememberFold(key, head, tail) {
    this.foldMemory.delete(key);
    this.foldMemory.set(key, {
      head: new Set(head.map(x => x.label)),
      tail: new Set(tail.map(x => x.label)),
    });
    if (this.foldMemory.size > 128) {
      const oldest = this.foldMemory.keys().next().value;
      if (oldest !== undefined) this.foldMemory.delete(oldest);
    }
  }

  computePlan() {
    const metric = this.metric;
    const rawFlame = Array.isArray(this.data?.flame) ? this.data.flame : [];
    const trackW = this.trackWidth();
    const groups = rawFlame
      .filter(g => metricVal(g, metric) > 0)
      .sort((a, b) => cmpMetric(a, b, metric, "label"));
    const total = groups.reduce((acc, g) => acc + metricVal(g, metric), 0);
    const groupByLabel = new Map();
    const childrenByLabel = new Map();
    for (const g of groups) {
      groupByLabel.set(g.label, g);
      const kids = (g.children || [])
        .filter(c => metricVal(c, metric) > 0)
        .sort((a, b) => cmpMetric(a, b, metric, "label"));
      childrenByLabel.set(g.label, kids);
    }

    const rootKey = this.foldKey("root");
    const { head: rootHead, tail: rootOther } = foldTier1(groups, total, metric, trackW, this.foldMemory.get(rootKey));
    if (groups.length && total) this.rememberFold(rootKey, rootHead, rootOther);
    const rootOtherLabels = new Set(rootOther.map(g => g.label));
    const rootOtherChildModels = new Set();
    for (const g of rootOther) {
      for (const c of (childrenByLabel.get(g.label) || [])) rootOtherChildModels.add(c.label);
    }
    const rootOtherTotal = rootOther.reduce((acc, g) => acc + metricVal(g, metric), 0);

    const childOtherCache = new Map();
    const zoomedChildOtherFor = label => {
      if (childOtherCache.has(label)) return childOtherCache.get(label);
      const kids = childrenByLabel.get(label) || [];
      const sum = kids.reduce((acc, c) => acc + metricVal(c, metric), 0);
      const zKey = this.foldKey(`z:${label}`);
      const { head, tail } = foldTier2Zoomed(kids, sum, metric, trackW, this.foldMemory.get(zKey));
      if (kids.length && sum) this.rememberFold(zKey, head, tail);
      const res = { kids, sum, head, tail, labels: new Set(tail.map(c => c.label)) };
      childOtherCache.set(label, res);
      return res;
    };

    const by = this.data?.by || this.by;
    const inRootOtherItem = item => (by === "key"
      ? rootOtherLabels.has(item.key)
      : rootOtherLabels.has(item.upstream) || rootOtherChildModels.has(item.key));

    return {
      rawFlame,
      groups,
      total,
      trackW,
      groupByLabel,
      childrenByLabel,
      rootHead,
      rootOther,
      rootOtherLabels,
      rootOtherChildModels,
      rootOtherTotal,
      zoomedChildOtherFor,
      inRootOtherItem,
      viewMode: "root",
      zoomedChildOther: [],
      zoomedChildOtherLabels: new Set(),
      zoomedChildOtherSum: 0,
    };
  }

  pruneFocus(plan) {
    if (!this.data) return;
    const by = this.data?.by || this.by;
    const items = this.data.items || [];
    const rawFlame = plan.rawFlame;

    if (this.zoom?.kind === "other") {
      if (plan.rootOther.length < 2) {
        this.zoom = null;
        if (this.focus?.kind === "other") this.focus = null;
      }
    } else if (this.zoom?.kind === "group") {
      const grp = plan.groupByLabel.get(this.zoom.label);
      if (!grp) {
        if (this.zoom.fromOther && plan.rootOther.length >= 2) {
          this.zoom = { kind: "other" };
          this.focus = { kind: "other" };
        } else {
          this.zoom = null;
        }
      } else {
        const inOther = plan.rootOtherLabels.has(this.zoom.label);
        let childOther = !!this.zoom.childOther;
        const f = this.focus;
        const focusedChild = (by === "key" && f?.kind === "leaf" && f.parent === this.zoom.label)
          ? f.model
          : (by === "model" && f?.kind === "item" && (grp.children || []).some(c => c.label === f.key))
            ? f.key
            : null;
        if (focusedChild) {
          const co = plan.zoomedChildOtherFor(this.zoom.label);
          childOther = co.tail.length >= 2 && co.labels.has(focusedChild);
        } else if (childOther) {
          const co = plan.zoomedChildOtherFor(this.zoom.label);
          if (co.tail.length < 2) {
            childOther = false;
            if (this.focus?.kind === "childOther") {
              this.focus = this.parentFocus(this.zoom.label);
            }
          }
        }
        if (inOther !== !!this.zoom.fromOther || childOther !== !!this.zoom.childOther) {
          this.zoom = { kind: "group", label: this.zoom.label, fromOther: inOther, childOther };
        }
      }
    }

    const f = this.focus;
    if (!f) return;
    if (f.kind === "other") {
      if (plan.rootOther.length < 2) this.focus = null;
    } else if (f.kind === "childOther") {
      if (!(this.zoom?.kind === "group" && this.zoom.label === f.parent && this.zoom.childOther)) {
        this.focus = this.zoom?.kind === "group" ? this.parentFocus(this.zoom.label) : null;
      }
    } else if (f.kind === "item") {
      if (!items.some(it => it.key === f.key)) this.focus = null;
    } else if (f.kind === "provider") {
      if (!rawFlame.some(g => g.label === f.provider)) this.focus = null;
    } else if (f.kind === "leaf") {
      const grp = rawFlame.find(g => g.label === f.parent);
      if (!grp || !(grp.children || []).some(c => c.label === f.model)) this.focus = null;
    } else if (by && !f.kind) {
      this.focus = null;
    }
  }

  finalizePlan(plan) {
    plan.viewMode = this.viewModeOf(this.zoom);
    if (this.zoom?.kind === "group" && this.zoom.childOther) {
      const co = plan.zoomedChildOtherFor(this.zoom.label);
      plan.zoomedChildOther = co.tail;
      plan.zoomedChildOtherLabels = co.labels;
      plan.zoomedChildOtherSum = co.tail.reduce((acc, c) => acc + metricVal(c, this.metric), 0);
    } else {
      plan.zoomedChildOther = [];
      plan.zoomedChildOtherLabels = new Set();
      plan.zoomedChildOtherSum = 0;
    }
  }

  isItemFocused(item, plan = this.lastPlan) {
    const f = this.focus;
    if (!f) return false;
    const by = this.data?.by || this.by;
    if (f.kind === "other") return !!plan?.inRootOtherItem(item);
    if (f.kind === "childOther") {
      return by === "model" ? !!plan?.zoomedChildOtherLabels.has(item.key) : item.key === f.parent;
    }
    if (by === "key") {
      return (f.kind === "item" && f.key === item.key) || (f.kind === "leaf" && f.parent === item.key);
    }
    return (f.kind === "item" && f.key === item.key) || (f.kind === "provider" && item.upstream === f.provider);
  }

  redraw(duration = 360, opts = {}) {
    const sorted = this.sortedItems();
    const colors = this.colorMap(sorted);
    const plan = this.computePlan();
    this.pruneFocus(plan);
    this.finalizePlan(plan);
    this.lastPlan = plan;
    this.renderFocusPill(plan);
    this.renderFlame(sorted, colors, plan, opts);
    this.renderTable(sorted, colors, plan);
    this.renderChart(sorted, colors, duration, plan);
  }

  renderFocusPill(plan) {
    if (!this.focus && !this.zoom) {
      this.focusEl.hidden = true;
      fill(this.focusEl, null);
      return;
    }
    this.focusEl.hidden = false;
    const by = this.data?.by || this.by;
    const z = this.zoom;
    const f = this.focus;
    const nodes = [];

    if (z?.kind === "other") {
      const n = plan?.rootOther.length || 0;
      nodes.push(h("button.focus-pill.zoom-back", {
        type: "button",
        title: "Zoom out to all (Esc)",
        onclick: () => this.clearAll(),
      }, "← all"));
      nodes.push(h("button.focus-pill", {
        type: "button",
        title: `Zoomed: other (${n}) — click or press Esc to zoom out`,
        onclick: () => this.stepBack(),
      }, h("span.fp-txt", `other (${n})`), h("span.fp-x", { "aria-hidden": "true" }, "×")));
    } else if (z?.kind === "group") {
      nodes.push(h("button.focus-pill.zoom-back", {
        type: "button",
        title: "Zoom out to all",
        onclick: () => this.clearAll(),
      }, "← all"));
      if (z.fromOther) {
        nodes.push(h("button.focus-pill.zoom-back", {
          type: "button",
          title: "Back to other",
          onclick: () => this.zoomToOther(),
        }, "← other"));
      }
      const hasChildFocus = (by === "key" && f?.kind === "leaf")
        || (by === "model" && f?.kind === "item");
      if (z.childOther) {
        nodes.push(h("button.focus-pill.zoom-back", {
          type: "button",
          title: `Back to ${z.label}`,
          onclick: () => this.exitChildOther(),
        }, `← ${z.label}`));
        const m = plan?.zoomedChildOther.length || 0;
        const pillLabel = hasChildFocus ? focusLabel(f) : `other models (${m})`;
        nodes.push(h("button.focus-pill", {
          type: "button",
          title: hasChildFocus
            ? `Focused: ${pillLabel} — click or press Esc to return to other models`
            : `Expanded: other models (${m}) — click or press Esc to go back`,
          onclick: () => this.stepBack(),
        }, h("span.fp-txt", pillLabel), h("span.fp-x", { "aria-hidden": "true" }, "×")));
      } else {
        const pillLabel = hasChildFocus ? focusLabel(f) : z.label;
        nodes.push(h("button.focus-pill", {
          type: "button",
          title: hasChildFocus
            ? `Focused: ${pillLabel} — click or press Esc to clear model focus`
            : `Zoomed: ${z.label} — click or press Esc to go back`,
          onclick: () => this.stepBack(),
        }, h("span.fp-txt", pillLabel), h("span.fp-x", { "aria-hidden": "true" }, "×")));
      }
    } else {
      const label = focusLabel(f);
      nodes.push(h("button.focus-pill", {
        type: "button",
        title: `Focused: ${label} — click or press Esc to clear`,
        onclick: () => this.clearAll(),
      }, h("span.fp-txt", label), h("span.fp-x", { "aria-hidden": "true" }, "×")));
    }

    fill(this.focusEl, nodes);
  }

  renderFlame(sorted, itemColors, plan, opts = {}) {
    const span = this.data?.span || this.span;
    const by = this.data?.by || this.by;
    const metric = this.metric;
    const shouldSwap = this.pendingFlameSwap && !opts.fromPoll && !opts.fromResize;
    const shouldSwapChildOther = this.pendingChildOtherSwap && !opts.fromPoll && !opts.fromResize;
    this.pendingFlameSwap = false;
    this.pendingChildOtherSwap = false;

    if (!this.data) {
      hideTooltip(this.flameEl);
      this.flameCache = null;
      fill(this.flameEl, h("div.flame-empty", "Loading usage…"));
      return;
    }

    if (!plan.total) {
      hideTooltip(this.flameEl);
      this.flameCache = null;
      this.hasRenderedFlame = true;
      const msg = sorted.length > 0 && metric === "$"
        ? `No priced usage in the last ${span} — switch to tok or req.`
        : `No usage in the last ${span}.`;
      fill(this.flameEl, h("div.flame-empty", msg));
      return;
    }

    const { total, trackW, viewMode } = plan;
    const inOtherGroupView = viewMode !== "root";
    const activeGroupLabel = this.zoom?.kind === "group" ? this.zoom.label : null;
    const isOtherZoomed = this.zoom?.kind === "other";
    const hasZoom = isOtherZoomed || activeGroupLabel !== null;

    const providerColors = by === "model"
      ? palette([...plan.rawFlame]
        .sort((a, b) => cmpStr(a.label, b.label))
        .map(g => ({ name: g.label, el: elOf(g.upstream || g.label) })))
      : null;

    const groupColorOf = g => (by === "key"
      ? (itemColors.get(g.label) || SERIES_PALETTE[fnv1a(g.label) % SERIES_PALETTE.length])
      : (providerColors.get(g.label) || elementShade(elOf(g.upstream || g.label), 0)));

    // Build Tier 1 entries: root track (head + other) or single drilled other-member group.
    const entries = [];
    if (inOtherGroupView) {
      const grp = activeGroupLabel ? plan.groupByLabel.get(activeGroupLabel) : null;
      if (grp) {
        entries.push({
          key: `g:${grp.label}`,
          kind: "group",
          g: grp,
          children: plan.childrenByLabel.get(grp.label) || [],
          isOther: false,
          isPassive: false,
        });
      }
    } else {
      for (const g of plan.rootHead) {
        entries.push({
          key: `g:${g.label}`,
          kind: "group",
          g,
          children: plan.childrenByLabel.get(g.label) || [],
          isOther: false,
          isPassive: false,
        });
      }
      if (plan.rootOther.length) {
        const agg = aggregateGroups(plan.rootOther, `other (${plan.rootOther.length})`, metric);
        entries.push({
          key: "other",
          kind: "other",
          g: agg,
          children: agg.children,
          isOther: true,
          isPassive: false,
        });
      }
    }

    const sig = `${by}|${viewMode}|${entries.map(e => e.key).join(";")}`;
    const wasRendered = this.hasRenderedFlame;
    const rebuilt = !this.flameCache || this.flameCache.sig !== sig;
    if (rebuilt || !opts.fromPoll) hideTooltip(this.flameEl);

    const showTip = (e, tip) => {
      if (!tip) return;
      const parts = [
        h("div.tip-head", tip.title),
        ...tip.rows.map(([k, v, cls]) => h("div.tip-row",
          h("span.tip-name.dim", k),
          h("span.tip-val", { class: cls || null }, v))),
      ];
      if (tip.members?.length) {
        parts.push(h("div.tip-extra",
          ...tip.members.map(m => h("div.tip-row",
            m.color ? h("i.tip-dot", { style: { background: m.color } }) : null,
            h("span.tip-name", m.name),
            h("span.tip-val.dim", m.val))),
          tip.moreCount > 0 ? h("div.tip-row.dim", h("span.tip-name", `+ ${tip.moreCount} more`)) : null));
      }
      if (tip.hint) parts.push(h("div.tip-hint", tip.hint));
      showTooltip(e.clientX, e.clientY, parts, { owner: this.flameEl });
    };
    const clearTip = () => hideTooltip(this.flameEl);

    if (rebuilt) {
      const recs = [];
      const groupNodes = entries.map(entry => {
        const rec = {
          key: entry.key,
          groupEl: null,
          t1: null,
          childrenEl: null,
          childrenSig: "",
          children: [],
          tip: null,
          onClick: null,
          isCollapsed: false,
        };
        const t1 = makeFlameCell(true, {
          type: "button",
          class: entry.isOther ? (entry.isPassive ? "is-other is-passive" : "is-other") : null,
          "aria-disabled": entry.isPassive ? "true" : null,
          onclick: () => rec.onClick?.(),
          onpointerenter: e => { if (e.pointerType === "mouse") showTip(e, rec.tip); },
          onpointermove: e => { if (e.pointerType === "mouse") showTip(e, rec.tip); },
          onpointerleave: () => clearTip(),
        }, !entry.isOther);
        const childrenEl = h("div.flame-children");
        const groupEl = h("div.flame-group", t1.btn, childrenEl);
        rec.t1 = t1;
        rec.childrenEl = childrenEl;
        rec.groupEl = groupEl;
        recs.push(rec);
        return groupEl;
      });
      const swap = wasRendered && shouldSwap && !reducedMotion();
      const track = h("div.flame-track", { class: swap ? "flame-swap" : null }, groupNodes);
      if (swap) attachSwapEnd(track);
      this.flameCache = { sig, track, recs };
    }

    const { track, recs } = this.flameCache;
    if (opts.fromResize) {
      track.classList.remove("flame-anim");
      if (this.flameAnimRestoreRaf) cancelAnimationFrame(this.flameAnimRestoreRaf);
      this.flameAnimRestoreRaf = requestAnimationFrame(() => {
        this.flameAnimRestoreRaf = 0;
        if (!reducedMotion() && this.flameCache?.track === track) {
          track.classList.add("flame-anim");
        }
      });
    } else if (!rebuilt && !reducedMotion() && !track.classList.contains("flame-anim")) {
      if (this.flameAnimRestoreRaf) {
        cancelAnimationFrame(this.flameAnimRestoreRaf);
        this.flameAnimRestoreRaf = 0;
      }
      track.classList.add("flame-anim");
      void track.offsetWidth;
    }

    const innerTrackW = Math.max(1, trackW - entries.length * 2);
    const rawViewShares = entries.map(e => (inOtherGroupView ? 1 : (total > 0 ? metricVal(e.g, metric) / total : 0)));
    const t1Floors = entries.map(e => (e.isOther
      ? Math.min(36 / innerTrackW, 0.30)
      : Math.min(14 / innerTrackW, 0.15)));
    const visWeights = normalizeVisualWeights(rawViewShares, t1Floors);
    const f = this.focus;

    entries.forEach((entry, idx) => {
      const rec = recs[idx];
      const { g, children, isOther, isPassive, kind } = entry;
      const gVal = metricVal(g, metric);
      const rawShareTotal = gVal / total;
      const visWeight = visWeights[idx];
      const gColor = isOther ? OTHER_COLOR : groupColorOf(g);

      const isZoomedTarget = (kind === "other" && isOtherZoomed)
        || (kind === "group" && activeGroupLabel !== null && g.label === activeGroupLabel);
      const isCollapsed = hasZoom && !isZoomedTarget;
      const targetGroupPx = isZoomedTarget
        ? Math.max(0, trackW - 2)
        : isCollapsed ? 0 : visWeight * innerTrackW;
      const inChildOther = isZoomedTarget && kind === "group" && !!this.zoom?.childOther;

      rec.isCollapsed = isCollapsed;
      rec.groupEl.style.flexGrow = isCollapsed ? "0" : isZoomedTarget ? "1" : String(visWeight);
      rec.groupEl.classList.toggle("is-collapsed", isCollapsed);
      if (isCollapsed) {
        if (typeof document !== "undefined" && rec.groupEl.contains(document.activeElement)) {
          document.activeElement.blur();
        }
        rec.groupEl.setAttribute("aria-hidden", "true");
      } else {
        rec.groupEl.removeAttribute("aria-hidden");
      }

      const gFocused = kind === "other"
        ? f?.kind === "other"
        : kind === "group" && (by === "key"
          ? (f?.kind === "item" && f.key === g.label)
          : (f?.kind === "provider" && f.provider === g.label));
      const gRelated = kind === "group" && (
        (by === "key" && f?.kind === "leaf" && f.parent === g.label)
        || (by === "model" && f?.kind === "item" && children.some(c => c.label === f.key))
        || inChildOther
      );
      const gDim = !hasZoom && !!f && !gFocused && !gRelated;

      rec.onClick = isPassive
        ? null
        : kind === "other"
          ? () => this.toggleOther()
          : () => this.toggleParent(g.label, inOtherGroupView);

      const gCost = money(g.cost_micros, g.unpriced);
      const gRows = [
        ["cost", gCost, gCost === "—" ? "dim" : "cost"],
        ["tokens", tok(g.tokens)],
        ["requests", int(g.requests)],
      ];
      if (inOtherGroupView && plan.rootOtherTotal > 0) gRows.push(["of other", pct1(gVal / plan.rootOtherTotal)]);
      gRows.push(["share", pct1(rawShareTotal)]);
      if (g.unpriced) gRows.push(["unpriced", int(g.unpriced), "warn"]);
      if (g.revoked_at) gRows.push(["status", `revoked ${stamp(g.revoked_at)}`, "dim"]);

      let tipMembers = null;
      let moreCount = 0;
      if (kind === "other") {
        const limit = 6;
        tipMembers = g.members.slice(0, limit).map(m => ({
          name: m.label,
          color: groupColorOf(m),
          val: pct1(total > 0 ? metricVal(m, metric) / total : 0),
        }));
        moreCount = Math.max(0, g.members.length - limit);
      }

      rec.tip = {
        title: g.label,
        rows: gRows,
        members: tipMembers,
        moreCount,
        hint: isPassive
          ? "listed in usage table"
          : kind === "other"
            ? (isZoomedTarget ? "click or press Esc to zoom out" : `click to expand ${g.members.length} items`)
            : inChildOther
              ? `click to show all models of ${g.label}`
              : isZoomedTarget
                ? (inOtherGroupView ? "click or press Esc to return to other" : "click or press Esc to zoom out")
                : "click to zoom in",
      };

      const t1Btn = rec.t1.btn;
      t1Btn.style.setProperty("--fc", gColor);
      t1Btn.classList.toggle("is-focus", gFocused || (isZoomedTarget && !gRelated));
      t1Btn.classList.toggle("is-rel", gRelated);
      t1Btn.classList.toggle("is-dim", gDim);
      t1Btn.classList.toggle("is-zoom", isZoomedTarget);
      t1Btn.setAttribute("aria-pressed", String(isZoomedTarget || gFocused));
      t1Btn.setAttribute("aria-label", `${g.label}: ${formatMetric(metric, gVal)} (${pct1(rawShareTotal)})`);
      if (isCollapsed) t1Btn.setAttribute("tabindex", "-1");
      else t1Btn.removeAttribute("tabindex");

      if (isCollapsed) {
        if (rebuilt) patchFlameCell(rec.t1, g.label, "", "none", isOther ? null : gColor);
        for (const cRec of rec.children) cRec.cell.btn.setAttribute("tabindex", "-1");
        return;
      }

      let t1Fit = "none";
      let t1Pct = pctCell(rawShareTotal);
      if (isZoomedTarget && targetGroupPx >= 230) {
        t1Fit = "full";
        if (kind === "other") {
          t1Pct = `${pct1(rawShareTotal)} of total`;
        } else if (inChildOther) {
          const m = plan.zoomedChildOther.length;
          const coShare = gVal > 0 ? plan.zoomedChildOtherSum / gVal : 0;
          t1Pct = `other models (${m}) · ${pct1(coShare)} of ${g.label}`;
        } else if (inOtherGroupView) {
          t1Pct = `${pct1(rawShareTotal)} of total`;
        } else {
          t1Pct = `100% of selection (${pct1(rawShareTotal)} of total)`;
        }
      } else if (targetGroupPx >= 112) {
        t1Fit = "full";
        if (inChildOther) t1Pct = `other models (${plan.zoomedChildOther.length})`;
      } else if (targetGroupPx >= 48) {
        t1Fit = "short";
      }
      patchFlameCell(rec.t1, g.label, t1Pct, t1Fit, isOther ? null : gColor);

      this.renderGroupChildren(rec, entry, {
        by,
        metric,
        total,
        trackW,
        targetGroupPx,
        isZoomedTarget,
        inOtherGroupView,
        inChildOther,
        groupColorOf,
        plan,
        showTip,
        clearTip,
        shouldSwapChildOther,
      });
    });

    if (rebuilt) {
      fill(this.flameEl, track);
    }
    this.hasRenderedFlame = true;
  }

  renderGroupChildren(rec, entry, ctx) {
    const { g, children, kind: gKind, isPassive } = entry;
    const {
      by, metric, total, targetGroupPx,
      isZoomedTarget, inOtherGroupView, inChildOther,
      groupColorOf, plan, showTip, clearTip, shouldSwapChildOther,
    } = ctx;

    const isOtherMembers = isZoomedTarget && gKind === "other";
    const childSum = children.reduce((acc, c) => acc + metricVal(c, metric), 0);
    const childSpecs = [];

    if (!isOtherMembers && (!children.length || !childSum)) {
      if (rec.childrenSig !== "empty") {
        rec.childrenSig = "empty";
        rec.children = [];
        fill(rec.childrenEl, h("div.flame-empty-sub", { "aria-hidden": "true" }));
      }
      rec.childrenEl.classList.remove("tight");
      return;
    }

    if (isOtherMembers) {
      const oKey = this.foldKey("other");
      const { head, more } = foldOtherResidual(plan.rootOther, plan.rootOtherTotal, metric, targetGroupPx, null, this.foldMemory.get(oKey));
      if (plan.rootOther.length && plan.rootOtherTotal) this.rememberFold(oKey, head, more);
      for (const m of head) {
        const mVal = metricVal(m, metric);
        const shareOther = plan.rootOtherTotal > 0 ? mVal / plan.rootOtherTotal : 0;
        childSpecs.push({
          key: `om:${m.label}`,
          kind: "otherMember",
          c: m,
          name: m.label,
          color: groupColorOf(m),
          hasDot: true,
          rawShareView: shareOther,
          rawShareParent: shareOther,
          rawShareTotal: mVal / total,
          isOther: false,
          isPassive: false,
        });
      }
      if (more.length) {
        const agg = aggregateGroups(more, `more (${more.length})`, metric);
        const oVal = metricVal(agg, metric);
        const shareOther = plan.rootOtherTotal > 0 ? oVal / plan.rootOtherTotal : 0;
        childSpecs.push({
          key: `om-more:${more.length}`,
          kind: "otherMore",
          c: agg,
          name: agg.label,
          color: OTHER_COLOR,
          hasDot: false,
          rawShareView: shareOther,
          rawShareParent: shareOther,
          rawShareTotal: oVal / total,
          isOther: true,
          isPassive: true,
        });
      }
    } else if (inChildOther) {
      const tail = plan.zoomedChildOther;
      const tailSum = plan.zoomedChildOtherSum;
      const pinChild = (by === "key" && this.focus?.kind === "leaf" && this.focus.parent === g.label)
        ? this.focus.model
        : (by === "model" && this.focus?.kind === "item" ? this.focus.key : null);
      const coKey = this.foldKey(`co:${g.label}`);
      const { head, more } = foldOtherResidual(tail, tailSum, metric, targetGroupPx, pinChild, this.foldMemory.get(coKey));
      if (tail.length && tailSum) this.rememberFold(coKey, head, more);
      for (const c of head) {
        const cVal = metricVal(c, metric);
        childSpecs.push({
          key: `co:${c.label}`,
          kind: "model",
          c,
          name: shortLeafLabel(c),
          rawShareView: tailSum > 0 ? cVal / tailSum : 0,
          rawShareParent: cVal / childSum,
          rawShareTotal: cVal / total,
          isOther: false,
          isPassive: false,
        });
      }
      if (more.length) {
        const agg = aggregateChildren(more, `more (${more.length})`);
        const oVal = metricVal(agg, metric);
        childSpecs.push({
          key: `co-more:${more.length}`,
          kind: "childMore",
          c: agg,
          name: agg.label,
          rawShareView: tailSum > 0 ? oVal / tailSum : 0,
          rawShareParent: oVal / childSum,
          rawShareTotal: oVal / total,
          isOther: true,
          isPassive: true,
        });
      }
    } else if (isZoomedTarget) {
      const { head, tail } = plan.zoomedChildOtherFor(g.label);
      for (const c of head) {
        const cVal = metricVal(c, metric);
        childSpecs.push({
          key: `m:${c.label}`,
          kind: "model",
          c,
          name: shortLeafLabel(c),
          rawShareView: cVal / childSum,
          rawShareParent: cVal / childSum,
          rawShareTotal: cVal / total,
          isOther: false,
          isPassive: false,
        });
      }
      if (tail.length) {
        const agg = aggregateChildren(tail, `other (${tail.length})`);
        const oVal = metricVal(agg, metric);
        childSpecs.push({
          key: `other:${tail.length}`,
          kind: "childOther",
          c: agg,
          name: agg.label,
          rawShareView: oVal / childSum,
          rawShareParent: oVal / childSum,
          rawShareTotal: oVal / total,
          isOther: true,
          isPassive: false,
        });
      }
    } else if (isPassive) {
      const agg = aggregateChildren(children, `${children.length} models`);
      const oVal = metricVal(agg, metric);
      childSpecs.push({
        key: `ps:${children.length}`,
        kind: "summary",
        c: agg,
        name: agg.label,
        rawShareView: 1,
        rawShareParent: 1,
        rawShareTotal: oVal / total,
        isOther: true,
        isPassive: true,
      });
    } else {
      const uKey = this.foldKey(`u:${g.label}`);
      const folded = foldTier2Unzoomed(children, childSum, metric, targetGroupPx, this.foldMemory.get(uKey));
      if (folded.mode === "summary") {
        this.foldMemory.delete(uKey);
        const agg = aggregateChildren(folded.tail, `${folded.tail.length} models`);
        const oVal = metricVal(agg, metric);
        childSpecs.push({
          key: `sum:${folded.tail.length}`,
          kind: "summary",
          c: agg,
          name: agg.label,
          rawShareView: 1,
          rawShareParent: 1,
          rawShareTotal: oVal / total,
          isOther: true,
          isPassive: false,
        });
      } else {
        this.rememberFold(uKey, folded.head, folded.tail);
        for (const c of folded.head) {
          const cVal = metricVal(c, metric);
          childSpecs.push({
            key: `m:${c.label}`,
            kind: "model",
            c,
            name: shortLeafLabel(c),
            rawShareView: cVal / childSum,
            rawShareParent: cVal / childSum,
            rawShareTotal: cVal / total,
            isOther: false,
            isPassive: false,
          });
        }
        if (folded.tail.length) {
          const agg = aggregateChildren(folded.tail, `other (${folded.tail.length})`);
          const oVal = metricVal(agg, metric);
          childSpecs.push({
            key: `other:${folded.tail.length}`,
            kind: "unzoomedOther",
            c: agg,
            name: agg.label,
            rawShareView: oVal / childSum,
            rawShareParent: oVal / childSum,
            rawShareTotal: oVal / total,
            isOther: true,
            isPassive: false,
          });
        }
      }
    }

    const childSig = childSpecs.map(sp => sp.key).join(",");
    const rebuiltChildren = rec.childrenSig !== childSig;
    if (rebuiltChildren) {
      rec.childrenSig = childSig;
      rec.children = [];
      const childNodes = childSpecs.map(sp => {
        const cRec = { cell: null, tip: null, onClick: null };
        const cls = sp.isOther
          ? (sp.isPassive ? "is-other is-passive" : "is-other")
          : sp.kind === "otherMember"
            ? "is-member"
            : modelTint(sp.c.label);
        const cell = makeFlameCell(false, {
          type: "button",
          class: cls,
          "aria-disabled": sp.isPassive ? "true" : null,
          onclick: () => cRec.onClick?.(),
          onpointerenter: e => { if (e.pointerType === "mouse") showTip(e, cRec.tip); },
          onpointermove: e => { if (e.pointerType === "mouse") showTip(e, cRec.tip); },
          onpointerleave: () => clearTip(),
        }, !!sp.hasDot);
        cRec.cell = cell;
        rec.children.push(cRec);
        return cell.btn;
      });
      fill(rec.childrenEl, childNodes);
      if (shouldSwapChildOther && (isZoomedTarget || gKind === "other") && !reducedMotion()) {
        rec.childrenEl.classList.remove("flame-swap");
        void rec.childrenEl.offsetWidth;
        rec.childrenEl.classList.add("flame-swap");
        attachSwapEnd(rec.childrenEl);
      }
    }

    const nChildren = childSpecs.length;
    const tightChildren = nChildren > 1 && targetGroupPx < nChildren * 6;
    rec.childrenEl.classList.toggle("tight", tightChildren);
    const childTrackPx = Math.max(1, targetGroupPx - (tightChildren ? 0 : Math.max(0, nChildren - 1) * 2));
    const cFloors = childSpecs.map(sp => (sp.isOther
      ? Math.min(36 / childTrackPx, 0.30)
      : sp.kind === "otherMember"
        ? Math.min(14 / childTrackPx, 0.15)
        : Math.min(10 / childTrackPx, 0.15)));
    const cWeights = normalizeVisualWeights(childSpecs.map(sp => sp.rawShareView), cFloors);
    const f = this.focus;
    const cParentOnly = (by === "key" && f?.kind === "item" && f.key === g.label)
      || (by === "model" && f?.kind === "provider" && f.provider === g.label);
    const cAllChildOther = inChildOther && f?.kind === "childOther" && f.parent === g.label;

    childSpecs.forEach((sp, ci) => {
      const cRec = rec.children[ci];
      const { c, kind: cKind, name, rawShareView, rawShareParent, rawShareTotal, isOther } = sp;
      const cVal = metricVal(c, metric);
      const cWeight = cWeights[ci];
      const cPx = cWeight * childTrackPx;
      const cColor = sp.color || (isOther ? OTHER_COLOR : modelShade(c, g.upstream || g.label));

      let cDirect = false;
      let cFocused = false;
      let cDim = false;
      if (isOtherMembers) {
        cFocused = false;
        cDim = false;
      } else if (gKind === "other") {
        cFocused = f?.kind === "other";
        cDim = !!f && !cFocused;
      } else if (cKind === "model") {
        const cTarget = by === "key"
          ? { kind: "leaf", parent: g.label, model: c.label }
          : { kind: "item", key: c.label };
        cDirect = sameFocus(f, cTarget);
        cFocused = cDirect || (!isZoomedTarget && cParentOnly);
        cDim = inChildOther
          ? (!!f && !cAllChildOther && !cDirect)
          : isZoomedTarget
            ? (!!f && !cParentOnly && !cDirect)
            : (!!f && !cFocused);
      } else if (cKind === "childOther") {
        cDim = !!f && !cParentOnly;
      } else if (cKind === "childMore") {
        cDim = !!f && !cAllChildOther;
      } else {
        cFocused = !isZoomedTarget && cParentOnly;
        cDim = !isZoomedTarget && !!f && !cFocused;
      }

      if (sp.isPassive) {
        cRec.onClick = null;
      } else if (cKind === "otherMember") {
        cRec.onClick = () => this.toggleParent(c.label, true);
      } else if (gKind === "other") {
        cRec.onClick = () => this.zoomToOther();
      } else if (cKind === "childOther") {
        cRec.onClick = () => this.zoomToChildOther(g.label);
      } else if (cKind === "summary" || cKind === "unzoomedOther") {
        cRec.onClick = () => this.toggleParent(g.label, inOtherGroupView);
      } else {
        cRec.onClick = () => this.toggleLeaf(g.label, c.label, inOtherGroupView);
      }

      const cCost = money(c.cost_micros, c.unpriced);
      const cRows = [
        ["cost", cCost, cCost === "—" ? "dim" : "cost"],
        ["tokens", tok(c.tokens)],
        ["requests", int(c.requests)],
      ];
      if (isOtherMembers || inChildOther) cRows.push(["of other", pct1(rawShareView)]);
      cRows.push(["of total", pct1(rawShareTotal)]);
      if (!isOtherMembers && cKind !== "summary") cRows.push([`of ${g.label}`, pct1(rawShareParent)]);
      if (c.unpriced) cRows.push(["unpriced", int(c.unpriced), "warn"]);
      if (c.revoked_at) cRows.push(["status", `revoked ${stamp(c.revoked_at)}`, "dim"]);

      let tipMembers = null;
      let moreCount = 0;
      if (cKind === "otherMore") {
        const limit = 8;
        tipMembers = c.members.slice(0, limit).map(m => ({
          name: m.label,
          color: groupColorOf(m),
          val: pct1(plan.rootOtherTotal > 0 ? metricVal(m, metric) / plan.rootOtherTotal : 0),
        }));
        moreCount = Math.max(0, c.members.length - limit);
      } else if (cKind === "summary" || cKind === "unzoomedOther" || cKind === "childOther" || cKind === "childMore") {
        const limit = cKind === "childOther" || cKind === "childMore" ? 8 : 6;
        const denom = cKind === "childMore" ? plan.zoomedChildOtherSum : childSum;
        tipMembers = c.members.slice(0, limit).map(m => ({
          name: shortLeafLabel(m),
          color: modelShade(m, g.upstream || g.label),
          val: pct1(denom > 0 ? metricVal(m, metric) / denom : 0),
        }));
        moreCount = Math.max(0, c.members.length - limit);
      }

      cRec.tip = {
        title: isOtherMembers ? c.label : cKind === "summary" ? `${g.label} · ${name}` : `${g.label} › ${c.label}`,
        rows: cRows,
        members: tipMembers,
        moreCount,
        hint: sp.isPassive
          ? "listed in usage table"
          : cKind === "otherMember"
            ? `click to zoom into ${c.label}`
            : gKind === "other"
              ? `click to expand ${g.members.length} items`
              : cKind === "childOther"
                ? `click to expand ${c.members.length} models`
                : cKind === "summary" || cKind === "unzoomedOther"
                  ? `click to zoom into ${g.label}`
                  : cDirect
                    ? "click to clear model focus"
                    : "click to focus model",
      };

      const btn = cRec.cell.btn;
      btn.style.flexGrow = String(cWeight);
      btn.style.setProperty("--fc", cColor);
      btn.classList.toggle("is-focus", cDirect || (!isZoomedTarget && cFocused));
      btn.classList.toggle("is-dim", cDim);
      btn.setAttribute("aria-pressed", String(cDirect));
      btn.setAttribute("aria-label", isOtherMembers
        ? `${c.label}: ${formatMetric(metric, cVal)} (${pct1(rawShareTotal)})`
        : `${g.label} › ${c.label}: ${formatMetric(metric, cVal)} (${pct1(rawShareTotal)})`);
      btn.removeAttribute("tabindex");

      const pctText = cKind === "summary"
        ? ""
        : (isOtherMembers || inChildOther)
          ? pctCell(rawShareView)
          : (isZoomedTarget ? pctCell(rawShareParent) : pctCell(rawShareTotal));
      const cFit = cKind === "summary"
        ? (cPx >= 44 ? "short" : "none")
        : cKind === "otherMember"
          ? (cPx >= 112 ? "full" : cPx >= 48 ? "short" : "none")
          : (cPx >= 108 ? "full" : cPx >= 44 ? "short" : "none");
      patchFlameCell(cRec.cell, name, pctText, cFit, sp.hasDot ? cColor : null);
    });
  }

  patchTableRow(rec, it, maxVal, color, by, span, metric, plan) {
    rec.item = it;
    const seenStamp = it.last_used_at ? stamp(it.last_used_at) : "";
    const nameParts = [it.key];
    if (it.upstream) nameParts[0] = `${it.key} (${it.upstream})`;
    if (it.revoked_at) nameParts.push(`revoked ${stamp(it.revoked_at)}`);
    if (seenStamp) nameParts.push(`last seen ${seenStamp}`);
    const nameTitle = nameParts.join(" · ");
    if (rec.nameCell && rec.nameCell.title !== nameTitle) rec.nameCell.title = nameTitle;
    const focused = this.isItemFocused(it, plan);
    const dimmed = !!this.focus && !focused;
    rec.tr.classList.toggle("is-focus", focused);
    rec.tr.classList.toggle("is-dim", dimmed);
    rec.tr.setAttribute("aria-pressed", String(focused));
    if (rec.color !== color) {
      rec.swatch.style.background = color;
      rec.color = color;
    }
    const drillBy = by === "key" ? "model" : "key";
    const drillHref = `#usage?by=${drillBy}&since=${span}&${by}=${encodeURIComponent(it.key)}`;
    if (rec.drillHref !== drillHref) {
      rec.drillA.setAttribute("href", drillHref);
      rec.drillHref = drillHref;
    }
    if (rec.seenTd) {
      const seenTxt = it.last_used_at ? ago(it.last_used_at) : "—";
      if (rec.seenTd.textContent !== seenTxt) rec.seenTd.textContent = seenTxt;
      if (rec.seenTd.title !== seenStamp) rec.seenTd.title = seenStamp;
    }
    applyBar(rec.reqTd, it.requests, maxVal, color, metric === "req");
    morphNumber(rec.reqTd, int(it.requests), it.requests, { duration: 220 });
    applyBar(rec.tokTd, it.tokens, maxVal, color, metric === "tok");
    morphNumber(rec.tokTd, tok(it.tokens), it.tokens, { duration: 220 });
    morphNumber(rec.cacheTd, cacheRate(it), cacheNum(it), { duration: 220 });
    const costText = !it.attempts && !it.requests ? "—" : money(it.cost_micros, it.unpriced);
    rec.costTd.classList.toggle("dim", costText === "—");
    rec.costTd.classList.toggle("cost", costText !== "—");
    const costTitle = it.unpriced ? `${int(it.unpriced)} unpriced` : "";
    if (rec.costTd.title !== costTitle) rec.costTd.title = costTitle;
    applyBar(rec.costTd, it.cost_micros, maxVal, color, metric === "$");
    morphNumber(rec.costTd, costText, it.cost_micros, { duration: 220 });
  }

  scrollFirstFocusedRow(sorted, rows, plan) {
    if (!this.scrollTableToFocus) return;
    this.scrollTableToFocus = false;
    const first = sorted.find(it => this.isItemFocused(it, plan));
    const tr = first ? rows.get(first.key)?.tr : null;
    if (!tr || !this.tableEl) return;
    const boxRect = this.tableEl.getBoundingClientRect();
    const rowRect = tr.getBoundingClientRect();
    if (!boxRect.height || !rowRect.height) return;
    const theadH = this.tableEl.querySelector("thead")?.getBoundingClientRect().height || 0;
    if (rowRect.top >= boxRect.top + theadH && rowRect.bottom <= boxRect.bottom) return;
    const relTop = rowRect.top - boxRect.top + this.tableEl.scrollTop;
    const top = Math.max(0, relTop - theadH - 4);
    if (typeof this.tableEl.scrollTo === "function") {
      this.tableEl.scrollTo({ top, behavior: reducedMotion() ? "auto" : "smooth" });
    } else {
      this.tableEl.scrollTop = top;
    }
  }

  renderTable(sorted, itemColors, plan) {
    const by = this.data?.by || this.by;
    const span = this.data?.span || this.span;
    const metric = this.metric;
    const maxVal = Math.max(0, ...sorted.map(it => metricVal(it, metric)));
    const keySig = `${by}|${sorted.map(it => `${it.key}:${it.upstream || ""}:${it.revoked_at || ""}`).join(";")}`;

    if (this.tableCache && this.tableCache.keySig === keySig && sorted.length) {
      const { reqTh, tokTh, costTh, rows } = this.tableCache;
      reqTh.classList.toggle("is-active", metric === "req");
      tokTh.classList.toggle("is-active", metric === "tok");
      costTh.classList.toggle("is-active", metric === "$");
      for (const it of sorted) {
        const rec = rows.get(it.key);
        if (rec) this.patchTableRow(rec, it, maxVal, itemColors.get(it.key) || SERIES_PALETTE[fnv1a(it.key) % SERIES_PALETTE.length], by, span, metric, plan);
      }
      this.scrollFirstFocusedRow(sorted, rows, plan);
      return;
    }

    const prevTop = this.tableEl.scrollTop;
    const reqTh = h("th.n.u-col-req", { class: metric === "req" ? "is-active" : null }, "req");
    const tokTh = h("th.n.u-col-tok", { class: metric === "tok" ? "is-active" : null }, "tokens");
    const costTh = h("th.n.u-col-cost", { class: metric === "$" ? "is-active" : null }, "cost");
    const head = h("thead", h("tr",
      h("th.u-col-name", by === "model" ? "model" : "key"),
      h("th.n.u-col-seen", { title: "last request in this window" }, "last seen"),
      reqTh,
      tokTh,
      h("th.n.u-col-cache", { title: "share of prompt tokens read from cache" }, "cache"),
      costTh));

    const rowMap = new Map();
    const bodyRows = sorted.length
      ? sorted.map(it => {
        const color = itemColors.get(it.key) || SERIES_PALETTE[fnv1a(it.key) % SERIES_PALETTE.length];
        const drillBy = by === "key" ? "model" : "key";
        const drillHref = `#usage?by=${drillBy}&since=${span}&${by}=${encodeURIComponent(it.key)}`;
        const nameTitle = it.revoked_at
          ? `${it.key} · revoked ${stamp(it.revoked_at)}`
          : it.upstream ? `${it.key} (${it.upstream})` : it.key;

        const swatch = h("i.u-swatch", { style: { background: color } });
        const drillA = h("a.u-drill", {
          href: drillHref,
          title: `Inspect ${it.key} history in Usage`,
          "aria-label": `Inspect ${it.key} history in Usage`,
          onclick: e => e.stopPropagation(),
        }, "history ↗");
        const nameCell = h("td.m.u-col-name", { title: nameTitle },
          h("div.u-name",
            swatch,
            by === "model" && it.upstream ? glyph(elOf(it.upstream)) : null,
            h("span.u-label", it.key),
            it.revoked_at ? h("span.tag.revoked", "revoked") : null,
            drillA));

        const seenTd = h("td.n.dim.u-col-seen");
        const reqTd = h("td.n.u-col-req.u-bar-cell");
        const tokTd = h("td.n.u-col-tok.u-bar-cell");
        const cacheTd = h("td.n.dim.u-col-cache");
        const costTd = h("td.n.u-col-cost.u-bar-cell");

        const rec = { tr: null, item: it, nameCell, swatch, color, drillA, drillHref, seenTd, reqTd, tokTd, cacheTd, costTd };
        const tr = h("tr", {
          class: it.revoked_at ? "click gone" : "click",
          role: "button",
          tabindex: "0",
          "aria-label": `${it.key}: toggle focus`,
          onclick: () => this.toggleItem(rec.item),
          onkeydown: e => {
            if (e.target !== e.currentTarget) return;
            if (e.key === "Enter" || e.key === " ") {
              e.preventDefault();
              this.toggleItem(rec.item);
            }
          },
        }, nameCell, seenTd, reqTd, tokTd, cacheTd, costTd);
        rec.tr = tr;
        this.patchTableRow(rec, it, maxVal, color, by, span, metric, plan);
        rowMap.set(it.key, rec);
        return tr;
      })
      : [h("tr", h("td.empty", { colspan: 6 }, this.data ? `No usage in the last ${span}.` : "Loading…"))];

    fill(this.tableEl, h("table.usage-table", head, h("tbody", bodyRows)));
    this.tableEl.scrollTop = prevTop;
    this.tableCache = sorted.length ? { keySig, reqTh, tokTh, costTh, rows: rowMap } : null;
    if (sorted.length) this.scrollFirstFocusedRow(sorted, rowMap, plan);
    else this.scrollTableToFocus = false;
  }

  renderChart(sorted, itemColors, duration = 360, plan) {
    const span = this.data?.span || this.span;
    const by = this.data?.by || this.by;
    const metric = this.metric;
    const buckets = Array.isArray(this.data?.buckets) ? this.data.buckets : [];
    const bucketMS = this.data?.bucket_ms || (span === "24h" ? 1800e3 : span === "30d" ? 86400e3 : 10800e3);
    const dir = buckets.length ? spanDir(this.lastChartSpan, span) : 0;

    const inChildOtherCohort = by === "model" && !!this.zoom?.childOther && !!plan?.zoomedChildOtherLabels.size;
    const inOtherCohort = !inChildOtherCohort && (
      this.focus?.kind === "other"
      || this.zoom?.kind === "other"
      || (this.zoom?.kind === "group" && !!this.zoom.fromOther)
    );
    const cohort = inChildOtherCohort
      ? sorted.filter(it => plan.zoomedChildOtherLabels.has(it.key))
      : inOtherCohort
        ? sorted.filter(it => plan.inRootOtherItem(it))
        : sorted;
    const pool = cohort.length ? cohort : sorted;

    const isCohortOverview = (inOtherCohort && this.focus?.kind === "other")
      || (inChildOtherCohort && this.focus?.kind === "childOther");

    // Plot top 6 of the active pool, swapping in an out-of-top-6 focused item so its curve still renders.
    let plotted = pool.slice(0, TOP_N);
    if (this.focus && !isCohortOverview && !plotted.some(it => this.isItemFocused(it, plan))) {
      const extra = pool.slice(TOP_N).find(it => this.isItemFocused(it, plan));
      if (extra) plotted = [...plotted.slice(0, TOP_N - 1), extra];
    }

    const fmt = v => formatMetric(metric, v);
    const hasSpecificFocus = !!this.focus && !isCohortOverview;
    const cum = this.cumulative;

    const series = plotted.map(it => {
      const focused = hasSpecificFocus && this.isItemFocused(it, plan);
      const rawVals = seriesOf(it, metric);
      let values = rawVals;
      if (cum) {
        values = new Array(buckets.length);
        let acc = 0;
        for (let i = 0; i < buckets.length; i++) {
          acc += Math.max(0, Number(rawVals[i]) || 0);
          values[i] = acc;
        }
      }
      return {
        item: it,
        key: it.key,
        label: it.key,
        upstream: it.upstream,
        color: itemColors.get(it.key) || SERIES_PALETTE[fnv1a(it.key) % SERIES_PALETTE.length],
        values,
        rawVals,
        focused,
        dimmed: hasSpecificFocus && !focused,
      };
    });

    const legendSig = `${by}|${series.map(sr => `${sr.key}:${sr.color}`).join(";")}`;
    if (series.length) {
      if (this.legendCache && this.legendCache.sig === legendSig) {
        for (const sr of series) {
          const btn = this.legendCache.chips.get(sr.key);
          if (!btn) continue;
          const direct = this.focus?.kind === "item" && this.focus.key === sr.key;
          btn.classList.toggle("is-focus", sr.focused);
          btn.classList.toggle("is-dim", sr.dimmed);
          btn.setAttribute("aria-pressed", String(direct));
        }
        if (this.chartCtrlsEl.parentNode !== this.legendEl) this.legendEl.append(this.chartCtrlsEl);
      } else {
        const chips = new Map();
        const chipBtns = series.map(sr => {
          const direct = this.focus?.kind === "item" && this.focus.key === sr.key;
          const chipLabel = by === "model" ? shortModelName(sr.label, sr.upstream) : sr.label;
          const btn = h("button.u-chip", {
            type: "button",
            class: sr.focused ? "is-focus" : sr.dimmed ? "is-dim" : null,
            "aria-pressed": String(direct),
            title: sr.label,
            onclick: () => this.toggleItem(sr.item),
          }, h("i", { style: { background: sr.color } }), h("span", chipLabel));
          chips.set(sr.key, btn);
          return btn;
        });
        fill(this.legendEl, chipBtns, this.chartCtrlsEl);
        this.legendCache = { sig: legendSig, chips };
      }
    } else {
      this.legendCache = null;
      fill(this.legendEl, h("span.dim", this.data ? `no ${by === "model" ? "model" : "key"} series` : "loading…"), this.chartCtrlsEl);
    }

    const focusedSeries = hasSpecificFocus ? series.filter(sr => sr.focused) : null;
    const chartSeries = focusedSeries?.length ? focusedSeries : series;
    const yScale = this.logScale ? "log" : "linear";
    const niceKind = metric === "$" ? "cost" : metric === "tok" ? "tok" : "req";
    renderSplineChart(this.svgEl, {
      idPrefix: "usg",
      mode: "overlay",
      count: buckets.length,
      series: chartSeries,
      W: 600,
      H: 204,
      padTop: 12,
      padBottom: 4,
      smooth: !cum,
      niceScale: niceKind,
      yScale,
      duration,
      unitKey: `${metric}:${yScale}`,
      formatValue: fmt,
      formatBucket: idx => (cum ? `Σ through ${bucketLabel(buckets[idx], bucketMS)}` : bucketLabel(buckets[idx], bucketMS)),
      formatExtra: cum ? idx => {
        let delta = 0;
        for (const sr of chartSeries) delta += Math.max(0, Number(sr.rawVals?.[idx]) || 0);
        return delta > 0
          ? [h("span.dim", "this bucket "), h("span", `+${fmt(delta)}`)]
          : h("span.dim", "no activity in this bucket");
      } : null,
      emptyHoverText: metric === "tok" ? "no tokens" : metric === "req" ? "no requests" : "no cost",
      showYLabels: true,
    });

    const metricName = metric === "tok" ? "tokens" : metric === "req" ? "requests" : "cost";
    this.svgEl.setAttribute("aria-label", `Usage ${cum ? "cumulative " : ""}${this.logScale ? "log-scale " : ""}${metricName} by ${by} over the last ${span}`);
    renderAxisTicks(this.axisEl, buckets.length ? axisTicks(span, buckets) : [], dir);
    if (this.data) {
      this.lastChartSpan = span;
      this.lastChartBy = by;
    }
  }
}
