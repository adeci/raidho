import { $, h, s, fill, glyph } from "./dom.js";
import { int, tok, money, pct, stamp } from "./fmt.js";
import { elOf } from "./tables.js";
import { palette, elementShade, bucketLabel, axisTicks, renderAxisTicks, spanDir, formatMetric } from "./chart.js";
import { renderSplineChart, showTooltip, hideTooltip } from "./spline.js";
import { morphNumber } from "./morph.js";

const BY_KEY = "raidho-usage-by";
const METRIC_KEY = "raidho-usage-metric";
const SPAN_KEY = "raidho-usage-span";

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
];
const OTHER_COLOR = "var(--s-other)";
const TOP_N = 6;

const reducedMotion = () => typeof matchMedia === "function" && matchMedia("(prefers-reduced-motion: reduce)").matches;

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

function sameFocus(a, b) {
  if (!a || !b || a.kind !== b.kind) return false;
  if (a.kind === "item") return a.key === b.key;
  if (a.kind === "provider") return a.provider === b.provider;
  if (a.kind === "leaf") return a.parent === b.parent && a.model === b.model;
  return false;
}

function focusLabel(f) {
  if (!f) return "";
  if (f.kind === "item") return f.key;
  if (f.kind === "provider") return f.provider;
  if (f.kind === "leaf") return `${f.parent} › ${f.model}`;
  return "";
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
    this.focus = null;
    this.zoom = null;
    this.data = null;

    this.flameCache = null;
    this.hasRenderedFlame = false;
    this.tableCache = null;
    this.legendCache = null;
    this.pendingSwitch = false;
    this.lastChartSpan = null;
    this.lastChartBy = null;

    // Build stable chart scaffolding once so hover listeners persist across polls.
    this.legendEl = h("div.usage-legend", { "aria-label": "Plotted series" });
    this.svgEl = s("svg", { viewBox: "0 0 600 204", preserveAspectRatio: "none", role: "img", "aria-label": "Usage trend over time" });
    this.plotEl = h("div.usage-plot", this.svgEl);
    this.axisEl = h("div.axis.usage-axis", { "aria-hidden": "true" });
    fill(this.chartEl, this.legendEl, this.plotEl, this.axisEl);

    initSeg(this.byEl, BY_OPTS, this.by, v => {
      if (this.by === v) return;
      this.by = v;
      this.pendingSwitch = true;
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
      this.pruneFocus();
      this.redraw(360);
    });

    initSeg(this.spanEl, SPAN_OPTS, this.span, v => {
      if (this.span === v) return;
      this.span = v;
      this.pendingSwitch = true;
      saveChoice(SPAN_KEY, v);
      syncSeg(this.spanEl, v);
      this.updateMoreLink();
      this.onFetch();
    });

    this.updateMoreLink();

    document.addEventListener("keydown", e => {
      if (e.key !== "Escape" || (!this.focus && !this.zoom)) return;
      if ($('[data-view="overview"]')?.hidden) return;
      if (e.target?.closest?.("input, textarea, select")) return;
      this.clearAll();
    });

    // Re-fit inline labels as groups resize during zoom transitions or viewport changes.
    this.groupRO = typeof ResizeObserver !== "undefined"
      ? new ResizeObserver(entries => {
        if (!this.flameCache) return;
        for (const entry of entries) {
          const rec = this.flameCache.byEl.get(entry.target);
          if (rec) this.syncGroupLabels(rec, entry.contentRect.width);
        }
      })
      : null;

    this.redraw();
  }

  params() {
    return { span: this.span, by: this.by };
  }

  updateMoreLink() {
    const href = `#usage?by=${this.by}&since=${this.span}`;
    fill(this.moreEl, h("a.more", { href }, "more"));
  }

  hasFlameGroup(label) {
    const flame = this.data?.flame || [];
    return flame.some(g => g.label === label && metricVal(g, this.metric) > 0);
  }

  clearAll() {
    this.zoom = null;
    this.focus = null;
    this.redraw();
  }

  clearLeafOnly() {
    if (!this.zoom) return this.clearAll();
    const by = this.data?.by || this.by;
    this.focus = by === "key" ? { kind: "item", key: this.zoom } : { kind: "provider", provider: this.zoom };
    this.redraw();
  }

  toggleParent(label) {
    const by = this.data?.by || this.by;
    const target = by === "key" ? { kind: "item", key: label } : { kind: "provider", provider: label };
    if (this.zoom === label) {
      this.zoom = null;
      this.focus = null;
    } else {
      this.zoom = this.hasFlameGroup(label) ? label : null;
      this.focus = target;
    }
    this.redraw();
  }

  toggleItem(item) {
    const by = this.data?.by || this.by;
    if (by === "key") {
      if (this.zoom === item.key || (this.focus?.kind === "item" && this.focus.key === item.key)) {
        this.zoom = null;
        this.focus = null;
      } else {
        this.zoom = this.hasFlameGroup(item.key) ? item.key : null;
        this.focus = { kind: "item", key: item.key };
      }
    } else {
      const target = { kind: "item", key: item.key };
      if (sameFocus(this.focus, target)) {
        this.zoom = null;
        this.focus = null;
      } else {
        this.focus = target;
        this.zoom = item.upstream && this.hasFlameGroup(item.upstream) ? item.upstream : null;
      }
    }
    this.redraw();
  }

  toggleLeaf(parent, model) {
    const by = this.data?.by || this.by;
    const target = by === "key" ? { kind: "leaf", parent, model } : { kind: "item", key: model };
    const parentFocus = by === "key" ? { kind: "item", key: parent } : { kind: "provider", provider: parent };
    if (sameFocus(this.focus, target)) {
      if (this.zoom === parent) {
        this.focus = parentFocus;
      } else {
        this.focus = null;
      }
    } else {
      if (this.hasFlameGroup(parent)) this.zoom = parent;
      this.focus = target;
    }
    this.redraw();
  }

  render(data) {
    const userSwitch = this.pendingSwitch
      || (this.lastChartSpan != null && data?.span && data.span !== this.lastChartSpan)
      || (this.lastChartBy != null && data?.by && data.by !== this.lastChartBy);
    this.pendingSwitch = false;
    this.data = data;
    this.pruneFocus();
    this.redraw(userSwitch ? 360 : 280);
  }

  sortedItems() {
    const raw = Array.isArray(this.data?.items) ? this.data.items : [];
    return [...raw].sort((a, b) => cmpMetric(a, b, this.metric, "key"));
  }

  colorMap(sorted) {
    const map = new Map();
    sorted.forEach((it, idx) => {
      map.set(it.key, idx < TOP_N ? SERIES_PALETTE[idx] : OTHER_COLOR);
    });
    return map;
  }

  pruneFocus() {
    if (!this.data) return;
    const items = this.data.items || [];
    const flame = this.data.flame || [];
    if (this.zoom && !this.hasFlameGroup(this.zoom)) {
      this.zoom = null;
    }
    const f = this.focus;
    if (!f) return;
    if (f.kind === "item") {
      if (!items.some(it => it.key === f.key)) this.focus = null;
    } else if (f.kind === "provider") {
      if (!flame.some(g => g.label === f.provider)) this.focus = null;
    } else if (f.kind === "leaf") {
      const grp = flame.find(g => g.label === f.parent);
      if (!grp || !(grp.children || []).some(c => c.label === f.model)) this.focus = null;
    }
  }

  isItemFocused(item) {
    const f = this.focus;
    if (!f) return false;
    const by = this.data?.by || this.by;
    if (by === "key") {
      return (f.kind === "item" && f.key === item.key) || (f.kind === "leaf" && f.parent === item.key);
    }
    return (f.kind === "item" && f.key === item.key) || (f.kind === "provider" && item.upstream === f.provider);
  }

  redraw(duration = 360) {
    this.renderFocusPill();
    const sorted = this.sortedItems();
    const colors = this.colorMap(sorted);
    this.renderFlame(sorted, colors);
    this.renderTable(sorted, colors);
    this.renderChart(sorted, colors, duration);
  }

  renderFocusPill() {
    if (!this.focus && !this.zoom) {
      this.focusEl.hidden = true;
      fill(this.focusEl, null);
      return;
    }
    this.focusEl.hidden = false;
    const by = this.data?.by || this.by;
    const nodes = [];
    if (this.zoom) {
      nodes.push(h("button.focus-pill.zoom-back", {
        type: "button",
        title: "Zoom out to all (Esc)",
        onclick: () => this.clearAll(),
      }, "← all"));
      const hasChildFocus = (by === "key" && this.focus?.kind === "leaf")
        || (by === "model" && this.focus?.kind === "item");
      const pillLabel = hasChildFocus ? focusLabel(this.focus) : this.zoom;
      nodes.push(h("button.focus-pill", {
        type: "button",
        title: hasChildFocus
          ? `Focused: ${pillLabel} — click to clear model focus, Esc to zoom out`
          : `Zoomed: ${this.zoom} — click or press Esc to zoom out`,
        onclick: () => (hasChildFocus ? this.clearLeafOnly() : this.clearAll()),
      }, h("span.fp-txt", pillLabel), h("span.fp-x", { "aria-hidden": "true" }, "×")));
    } else {
      const label = focusLabel(this.focus);
      nodes.push(h("button.focus-pill", {
        type: "button",
        title: `Focused: ${label} — click or press Esc to clear`,
        onclick: () => this.clearAll(),
      }, h("span.fp-txt", label), h("span.fp-x", { "aria-hidden": "true" }, "×")));
    }
    fill(this.focusEl, nodes);
  }

  syncGroupLabels(rec, groupPx) {
    // Keep existing text while a collapsed sibling fades out instead of popping on frame 0.
    if (rec.isCollapsed) return;
    const px = Math.max(0, groupPx || 0);
    let t1Sig = "none";
    let t1Kids = null;
    if (rec.isZoomedTarget && px >= 230) {
      const text = `100% of selection (${pct1(rec.share)} of total)`;
      t1Sig = `zoom:${rec.label}:${text}:${rec.color}`;
      t1Kids = [
        h("i.fl-dot", { style: { background: rec.color } }),
        h("span.fl-name", rec.label),
        h("span.fl-sep", "·"),
        h("span.fl-pct", text),
      ];
    } else if (px >= 112) {
      const pTxt = pct(rec.share);
      t1Sig = `full:${rec.label}:${pTxt}:${rec.color}`;
      t1Kids = [
        h("i.fl-dot", { style: { background: rec.color } }),
        h("span.fl-name", rec.label),
        h("span.fl-sep", "·"),
        h("span.fl-pct", pTxt),
      ];
    } else if (px >= 48) {
      t1Sig = `short:${rec.label}:${rec.color}`;
      t1Kids = [
        h("i.fl-dot", { style: { background: rec.color } }),
        h("span.fl-name", rec.label),
      ];
    }
    if (rec.t1Sig !== t1Sig) {
      rec.t1Sig = t1Sig;
      fill(rec.t1Btn, t1Kids);
    }

    const nChildren = rec.children.length;
    if (!nChildren) return;
    const gapTotal = rec.tight ? 0 : Math.max(0, nChildren - 1) * 2;
    const childTrackPx = Math.max(0, px - gapTotal);
    for (const cRec of rec.children) {
      const cPx = cRec.shareParent * childTrackPx;
      let cSig = "none";
      let cKids = null;
      const pTxt = rec.isZoomedTarget ? pct(cRec.shareParent) : pct(cRec.shareTotal);
      if (cPx >= 108) {
        cSig = `full:${cRec.short}:${pTxt}`;
        cKids = [h("span.fl-name", cRec.short), h("span.fl-sep", "·"), h("span.fl-pct", pTxt)];
      } else if (cPx >= 44) {
        cSig = `short:${cRec.short}`;
        cKids = [h("span.fl-name", cRec.short)];
      }
      if (cRec.sig !== cSig) {
        cRec.sig = cSig;
        fill(cRec.btn, cKids);
      }
    }
  }

  renderFlame(sorted, itemColors) {
    hideTooltip(this.flameEl);
    const span = this.data?.span || this.span;
    const by = this.data?.by || this.by;
    const metric = this.metric;
    const rawFlame = Array.isArray(this.data?.flame) ? this.data.flame : [];

    if (!this.data) {
      this.groupRO?.disconnect();
      this.flameCache = null;
      fill(this.flameEl, h("div.flame-empty", "Loading usage…"));
      return;
    }

    const groups = rawFlame
      .filter(g => metricVal(g, metric) > 0)
      .sort((a, b) => cmpMetric(a, b, metric, "label"));
    const total = groups.reduce((acc, g) => acc + metricVal(g, metric), 0);

    if (!total) {
      this.groupRO?.disconnect();
      this.flameCache = null;
      this.hasRenderedFlame = true;
      const msg = sorted.length > 0 && metric === "$"
        ? `No priced usage in the last ${span} — switch to tok or req.`
        : `No usage in the last ${span}.`;
      fill(this.flameEl, h("div.flame-empty", msg));
      return;
    }

    const activeZoom = this.zoom && groups.some(g => g.label === this.zoom) ? this.zoom : null;
    const groupData = groups.map(g => {
      const children = (g.children || [])
        .filter(c => metricVal(c, metric) > 0)
        .sort((a, b) => cmpMetric(a, b, metric, "label"));
      return { g, children };
    });

    const sig = `${by}|${groupData.map(({ g, children }) => `${g.label}:${children.map(c => c.label).join(",")}`).join(";")}`;

    const showTip = (e, tip) => {
      if (!tip) return;
      showTooltip(e.clientX, e.clientY, [
        h("div.tip-head", tip.title),
        ...tip.rows.map(([k, v, cls]) => h("div.tip-row",
          h("span.tip-name.dim", k),
          h("span.tip-val", { class: cls || null }, v))),
        h("div.tip-hint", tip.hint),
      ], { owner: this.flameEl });
    };
    const clearTip = () => hideTooltip(this.flameEl);

    const trackW = Math.max(320, (this.flameEl.clientWidth || 1000) - 4 - (activeZoom ? 0 : Math.max(0, groups.length - 1) * 2));
    const wasRendered = this.hasRenderedFlame;
    const rebuilt = !this.flameCache || this.flameCache.sig !== sig;
    if (rebuilt) {
      this.groupRO?.disconnect();
      const byEl = new WeakMap();
      const recs = [];
      const groupNodes = groupData.map(({ g, children }) => {
        const rec = {
          label: g.label,
          groupEl: null,
          t1Btn: null,
          childrenEl: null,
          children: [],
          tip: null,
          t1Sig: "",
          share: 0,
          color: OTHER_COLOR,
          isZoomedTarget: false,
          isCollapsed: false,
          tight: false,
          targetPx: 0,
        };

        const t1Btn = h("button.flame-cell.tier1", {
          type: "button",
          onclick: () => this.toggleParent(g.label),
          onpointerenter: e => { if (e.pointerType === "mouse") showTip(e, rec.tip); },
          onpointermove: e => { if (e.pointerType === "mouse") showTip(e, rec.tip); },
          onpointerleave: e => { if (e.pointerType === "mouse") clearTip(); },
        });
        rec.t1Btn = t1Btn;

        const childNodes = children.length
          ? children.map((c, ci) => {
            const cRec = {
              label: c.label,
              short: shortLeafLabel(c),
              btn: null,
              tip: null,
              sig: "",
              shareTotal: 0,
              shareParent: 0,
            };
            const btn = h("button.flame-cell.tier2", {
              type: "button",
              class: `tint-${ci % 3}`,
              onclick: () => this.toggleLeaf(g.label, c.label),
              onpointerenter: e => { if (e.pointerType === "mouse") showTip(e, cRec.tip); },
              onpointermove: e => { if (e.pointerType === "mouse") showTip(e, cRec.tip); },
              onpointerleave: e => { if (e.pointerType === "mouse") clearTip(); },
            });
            cRec.btn = btn;
            rec.children.push(cRec);
            return btn;
          })
          : [h("div.flame-empty-sub", { "aria-hidden": "true" })];

        const childrenEl = h("div.flame-children", childNodes);
        const groupEl = h("div.flame-group", t1Btn, childrenEl);
        groupEl.addEventListener("transitionend", e => {
          if (e.target === groupEl && e.propertyName === "flex-grow") {
            const w = groupEl.getBoundingClientRect().width;
            this.syncGroupLabels(rec, w > 0 ? w : rec.targetPx);
          }
        });
        rec.childrenEl = childrenEl;
        rec.groupEl = groupEl;
        byEl.set(groupEl, rec);
        recs.push(rec);
        return groupEl;
      });

      const track = h("div.flame-track", { class: wasRendered && !reducedMotion() ? "flame-swap" : null }, groupNodes);
      this.flameCache = { sig, track, recs, byEl };
    }

    const { track, recs } = this.flameCache;
    // Smooth flex-grow/gap/opacity transitions on in-place updates (zoom, metric, matching-label span swaps).
    if (!rebuilt && !reducedMotion() && !track.classList.contains("flame-anim")) {
      track.classList.remove("flame-swap");
      track.classList.add("flame-anim");
      void track.offsetWidth;
    }
    track.classList.toggle("zoomed", !!activeZoom);

    const providerColors = by === "model"
      ? palette(groups.map(g => ({ name: g.label, el: elOf(g.upstream || g.label) })))
      : null;

    const f = this.focus;
    const instant = rebuilt || reducedMotion();

    groupData.forEach(({ g, children }, idx) => {
      const rec = recs[idx];
      const gVal = metricVal(g, metric);
      const gShare = gVal / total;
      const gColor = by === "key"
        ? (itemColors.get(g.label) || OTHER_COLOR)
        : (providerColors.get(g.label) || elementShade(elOf(g.upstream || g.label), 0));

      const isZoomedTarget = activeZoom === g.label;
      const isCollapsed = !!activeZoom && !isZoomedTarget;
      const targetGroupPx = isZoomedTarget ? trackW : isCollapsed ? 0 : gShare * trackW;

      const gFocused = by === "key"
        ? (f?.kind === "item" && f.key === g.label)
        : (f?.kind === "provider" && f.provider === g.label);
      const gRelated = by === "key"
        ? (f?.kind === "leaf" && f.parent === g.label)
        : (f?.kind === "item" && children.some(c => c.label === f.key));
      const gDim = !activeZoom && !!f && !gFocused && !gRelated;

      rec.share = gShare;
      rec.color = gColor;
      rec.isZoomedTarget = isZoomedTarget;
      rec.isCollapsed = isCollapsed;
      rec.targetPx = targetGroupPx;

      // Normalized flex-grow keeps the sum of sibling flex-grow === 1.0 at
      // every intermediate frame of zoom-in and zoom-out transitions.
      rec.groupEl.style.flexGrow = isCollapsed ? "0" : isZoomedTarget ? "1" : String(gShare);
      rec.groupEl.classList.toggle("is-collapsed", isCollapsed);

      const gCost = money(g.cost_micros, g.unpriced);
      const gRows = [
        ["cost", gCost, gCost === "—" ? "dim" : "cost"],
        ["tokens", tok(g.tokens)],
        ["requests", int(g.requests)],
        ["share", pct1(gShare)],
      ];
      if (g.unpriced) gRows.push(["unpriced", int(g.unpriced), "warn"]);
      if (g.revoked_at) gRows.push(["status", `revoked ${stamp(g.revoked_at)}`, "dim"]);
      rec.tip = {
        title: g.label,
        rows: gRows,
        hint: isZoomedTarget ? "click or press Esc to zoom out" : "click to zoom in",
      };

      const t1 = rec.t1Btn;
      t1.style.setProperty("--fc", gColor);
      t1.classList.toggle("is-focus", gFocused || (isZoomedTarget && !gRelated));
      t1.classList.toggle("is-rel", gRelated);
      t1.classList.toggle("is-dim", gDim);
      t1.classList.toggle("is-zoom", isZoomedTarget);
      t1.setAttribute("aria-pressed", String(isZoomedTarget || gFocused));
      t1.setAttribute("aria-label", `${g.label}: ${formatMetric(metric, gVal)} (${pct1(gShare)})`);
      if (isCollapsed) t1.setAttribute("tabindex", "-1");
      else t1.removeAttribute("tabindex");

      const childSum = children.reduce((acc, c) => acc + metricVal(c, metric), 0);
      const tightChildren = children.length > 1 && targetGroupPx < children.length * 6;
      rec.tight = tightChildren;
      rec.childrenEl.classList.toggle("tight", tightChildren);

      const seenEl = {};
      children.forEach((c, ci) => {
        const cRec = rec.children[ci];
        const cVal = metricVal(c, metric);
        const cShareTotal = cVal / total;
        const cShareParent = childSum > 0 ? cVal / childSum : 0;
        const el = elOf(c.upstream || g.upstream || g.label);
        const shadeIdx = (seenEl[el] = (seenEl[el] ?? -1) + 1);
        const cColor = elementShade(el, shadeIdx);

        const cTarget = by === "key"
          ? { kind: "leaf", parent: g.label, model: c.label }
          : { kind: "item", key: c.label };
        const cDirect = sameFocus(f, cTarget);
        const cParentOnly = (by === "key" && f?.kind === "item" && f.key === g.label)
          || (by === "model" && f?.kind === "provider" && f.provider === g.label);
        const cFocused = cDirect || (!isZoomedTarget && cParentOnly);
        const cDim = isZoomedTarget
          ? (!!f && !cParentOnly && !cDirect)
          : (!!f && !cFocused);

        const cCost = money(c.cost_micros, c.unpriced);
        const cRows = [
          ["cost", cCost, cCost === "—" ? "dim" : "cost"],
          ["tokens", tok(c.tokens)],
          ["requests", int(c.requests)],
          ["of total", pct1(cShareTotal)],
          [`of ${g.label}`, pct1(cShareParent)],
        ];
        if (c.unpriced) cRows.push(["unpriced", int(c.unpriced), "warn"]);
        cRec.shareTotal = cShareTotal;
        cRec.shareParent = cShareParent;
        cRec.tip = {
          title: `${g.label} › ${c.label}`,
          rows: cRows,
          hint: cDirect ? "click to clear model focus" : "click to focus model",
        };

        const btn = cRec.btn;
        btn.style.flexGrow = String(cShareParent);
        btn.style.setProperty("--fc", cColor);
        btn.classList.toggle("is-focus", cDirect || (!isZoomedTarget && cFocused));
        btn.classList.toggle("is-dim", cDim);
        btn.setAttribute("aria-pressed", String(cDirect));
        btn.setAttribute("aria-label", `${g.label} › ${c.label}: ${formatMetric(metric, cVal)} (${pct1(cShareTotal)})`);
        if (isCollapsed) btn.setAttribute("tabindex", "-1");
        else btn.removeAttribute("tabindex");
      });

      const curPx = rebuilt ? 0 : rec.groupEl.getBoundingClientRect().width;
      this.syncGroupLabels(rec, instant || curPx <= 0 ? targetGroupPx : curPx);
    });

    if (rebuilt) {
      fill(this.flameEl, track);
      if (this.groupRO) {
        for (const rec of recs) this.groupRO.observe(rec.groupEl);
      }
    }
    this.hasRenderedFlame = true;
  }

  patchTableRow(rec, it, maxVal, color, by, span, metric) {
    rec.item = it;
    const focused = this.isItemFocused(it);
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

  renderTable(sorted, itemColors) {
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
        if (rec) this.patchTableRow(rec, it, maxVal, itemColors.get(it.key) || OTHER_COLOR, by, span, metric);
      }
      return;
    }

    const prevTop = this.tableEl.scrollTop;
    const reqTh = h("th.n.u-col-req", { class: metric === "req" ? "is-active" : null }, "req");
    const tokTh = h("th.n.u-col-tok", { class: metric === "tok" ? "is-active" : null }, "tokens");
    const costTh = h("th.n.u-col-cost", { class: metric === "$" ? "is-active" : null }, "cost");
    const head = h("thead", h("tr",
      h("th.u-col-name", by === "model" ? "model" : "key"),
      reqTh,
      tokTh,
      h("th.n.u-col-cache", { title: "share of prompt tokens read from cache" }, "cache"),
      costTh));

    const rowMap = new Map();
    const bodyRows = sorted.length
      ? sorted.map(it => {
        const color = itemColors.get(it.key) || OTHER_COLOR;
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

        const reqTd = h("td.n.u-col-req.u-bar-cell");
        const tokTd = h("td.n.u-col-tok.u-bar-cell");
        const cacheTd = h("td.n.dim.u-col-cache");
        const costTd = h("td.n.u-col-cost.u-bar-cell");

        const rec = { tr: null, item: it, swatch, color, drillA, drillHref, reqTd, tokTd, cacheTd, costTd };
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
        }, nameCell, reqTd, tokTd, cacheTd, costTd);
        rec.tr = tr;
        this.patchTableRow(rec, it, maxVal, color, by, span, metric);
        rowMap.set(it.key, rec);
        return tr;
      })
      : [h("tr", h("td.empty", { colspan: 5 }, this.data ? `No usage in the last ${span}.` : "Loading…"))];

    fill(this.tableEl, h("table.usage-table", head, h("tbody", bodyRows)));
    this.tableEl.scrollTop = prevTop;
    this.tableCache = sorted.length ? { keySig, reqTh, tokTh, costTh, rows: rowMap } : null;
  }

  renderChart(sorted, itemColors, duration = 360) {
    const span = this.data?.span || this.span;
    const by = this.data?.by || this.by;
    const metric = this.metric;
    const buckets = Array.isArray(this.data?.buckets) ? this.data.buckets : [];
    const bucketMS = this.data?.bucket_ms || (span === "24h" ? 1800e3 : span === "30d" ? 86400e3 : 10800e3);
    const dir = buckets.length ? spanDir(this.lastChartSpan, span) : 0;

    // Plot top 6, swapping in an out-of-top-6 focused item so its curve still renders.
    let plotted = sorted.slice(0, TOP_N);
    if (this.focus && !plotted.some(it => this.isItemFocused(it))) {
      const extra = sorted.slice(TOP_N).find(it => this.isItemFocused(it));
      if (extra) plotted = [...plotted.slice(0, TOP_N - 1), extra];
    }

    const fmt = v => formatMetric(metric, v);
    const hasFocus = !!this.focus;

    const series = plotted.map(it => {
      const focused = this.isItemFocused(it);
      return {
        item: it,
        key: it.key,
        label: it.key,
        upstream: it.upstream,
        color: itemColors.get(it.key) || "var(--accent)",
        values: seriesOf(it, metric),
        focused,
        dimmed: hasFocus && !focused,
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
      } else {
        const chips = new Map();
        fill(this.legendEl, series.map(sr => {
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
        }));
        this.legendCache = { sig: legendSig, chips };
      }
    } else {
      this.legendCache = null;
      fill(this.legendEl, h("span.dim", this.data ? `no ${by === "model" ? "model" : "key"} series` : "loading…"));
    }

    renderSplineChart(this.svgEl, {
      idPrefix: "usg",
      mode: "overlay",
      count: buckets.length,
      series,
      W: 600,
      H: 204,
      padTop: 8,
      padBottom: 4,
      smooth: true,
      headroom: 1.12,
      duration,
      unitKey: metric,
      formatValue: fmt,
      formatBucket: idx => bucketLabel(buckets[idx], bucketMS),
      emptyHoverText: metric === "tok" ? "no tokens" : metric === "req" ? "no requests" : "no cost",
      showYLabels: true,
    });

    const metricName = metric === "tok" ? "tokens" : metric === "req" ? "requests" : "cost";
    this.svgEl.setAttribute("aria-label", `Usage ${metricName} by ${by} over the last ${span}`);
    renderAxisTicks(this.axisEl, buckets.length ? axisTicks(span, buckets) : [], dir);
    if (this.data) {
      this.lastChartSpan = span;
      this.lastChartBy = by;
    }
  }
}
